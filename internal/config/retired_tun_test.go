package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Nodes that saved gateway.yaml through the API before TUN support was
// removed still carry a data_plane.tun block (configstore writes the whole
// Config back). Such a file must keep loading, and the block must not be
// written back.
func TestLoad_AcceptsRetiredTUNBlock(t *testing.T) {
	example, err := os.ReadFile("../../configs/gateway.example.yaml")
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	const tunBlock = "data_plane:\n" +
		"  tun:\n" +
		"    enabled: false\n" +
		"    interface_name: utun-turnout\n" +
		"    address: 172.19.0.1/30\n" +
		"    fwmark: 66\n" +
		"    routing_table: 100\n" +
		"    stack: system\n"
	body := strings.Replace(string(example), "data_plane:\n", tunBlock, 1)
	if body == string(example) {
		t.Fatal("test premise broken: example has no data_plane: line")
	}
	p := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(p)
	if err != nil {
		t.Fatalf("a yaml with the retired tun block must load: %v", err)
	}
	if !c.DataPlane.RetiredTUN.present {
		t.Error("retired tun block was not detected")
	}

	out, err := yaml.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "tun:") {
		t.Errorf("retired tun block must not be written back:\n%s", out)
	}
}
