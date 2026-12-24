package forwarder

import (
	"os/exec"
	"strings"
	"testing"
)

// The engine is GPL-3.0 and the rest of the repository is MIT. Only the
// forwarder command may link the engine or this package.
func TestOnlyTheForwarderLinksTheEngine(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not available")
	}
	const module = "github.com/turnout-gateway/turnout-gateway"
	list := func(args ...string) []string {
		cmd := exec.Command(goBin, append([]string{"list"}, args...)...)
		cmd.Dir = "../.."
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %v: %v", args, err)
		}
		return strings.Fields(string(out))
	}
	var mains []string
	for _, pkg := range list("-f", `{{if eq .Name "main"}}{{.ImportPath}}{{end}}`, "./...") {
		if pkg != module+"/cmd/forwarder" {
			mains = append(mains, pkg)
		}
	}
	if len(mains) == 0 {
		t.Fatal("no commands found")
	}
	for _, dep := range list(append([]string{"-deps"}, mains...)...) {
		if dep == module+"/internal/forwarder" || strings.HasPrefix(dep, enginePath) {
			t.Errorf("a command other than cmd/forwarder depends on %s", dep)
		}
	}
	linked := false
	for _, dep := range list("-deps", "./cmd/forwarder") {
		linked = linked || dep == enginePath+"/hub/executor"
	}
	if !linked {
		t.Error("cmd/forwarder does not link the engine")
	}
}
