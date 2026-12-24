package forwarder

import (
	C "github.com/metacubex/mihomo/constant"

	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
)

// snapshot is the line report: what real client connections have shown about
// every member and group the engine is serving right now.
func (r *registry) snapshot() linestat.Snapshot {
	live := r.live.Load()
	s := linestat.Snapshot{
		Mode:      string(live.settings.Mode),
		Forwarder: Version,
		Engine:    C.Version,
		Reloads:   r.reloads.Load(),
		At:        r.now(),
		Members:   map[string]linestat.Member{},
		Groups:    make(map[string]linestat.Group, len(live.groups)),
	}
	for name, g := range live.groups {
		s.Groups[name] = g.st.report(g.Now())
		for _, p := range g.Fallback.GetProxies(false) {
			if _, ok := s.Members[p.Name()]; !ok {
				s.Members[p.Name()] = r.member(p.Name()).report()
			}
		}
	}
	return s
}
