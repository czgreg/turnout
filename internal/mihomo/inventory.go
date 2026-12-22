package mihomo

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"

	"github.com/turnout-gateway/turnout-gateway/internal/subscribe"
	"gopkg.in/yaml.v3"
)

// A private dynamic type prevents subscription fields from opting into
// restoration. The already-rendered proxy must round-trip without re-encoding
// protocol-specific options or making a second persistent credential store.
type savedProxy map[string]any

func proxyIdentity(p map[string]any) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

func RestoreMissing(path string, inv *subscribe.Inventory, owners, identities map[string]string) error {
	if !inv.Missing {
		return nil
	}
	wanted := map[string]string{}
	for tag, id := range owners {
		if inv.Unresolved[id] && inv.Allowed(tag) && inv.Owners[tag] == "" && identities[tag] != "" {
			wanted[tag] = id
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	var doc struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return fmt.Errorf("cannot read saved proxy inventory")
	}
	for _, p := range doc.Proxies {
		tag, _ := p["name"].(string)
		id, ok := wanted[tag]
		if !ok {
			continue
		}
		digest, err := proxyIdentity(p)
		if err != nil || digest != identities[tag] {
			continue
		}
		delete(p, "interface-name")
		inv.Out = append(inv.Out, subscribe.Outbound{"tag": tag, "_verified_proxy": savedProxy(p)})
		inv.Owners[tag] = id
		delete(wanted, tag)
	}
	if len(wanted) > 0 {
		return fmt.Errorf("cannot verify %d saved proxy identities", len(wanted))
	}
	return nil
}
