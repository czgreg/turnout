// Package forwarder is the gateway's forwarding program: the mihomo engine
// linked as a library, with the gateway's own line group in place of the
// engine's fallback group. It takes the engine's command line and serves the
// engine's management API, so it installs where the stock binary did.
//
// This package links GPL-3.0 code. Nothing outside cmd/forwarder may import
// it; see LICENSE.md in this directory.
package forwarder

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
	"github.com/metacubex/mihomo/component/updater"
	"github.com/metacubex/mihomo/config"
	C "github.com/metacubex/mihomo/constant"
	"github.com/metacubex/mihomo/constant/features"
	"github.com/metacubex/mihomo/hub"
	"github.com/metacubex/mihomo/hub/executor"
	"github.com/metacubex/mihomo/hub/route"
	"github.com/metacubex/mihomo/log"
	"go.uber.org/automaxprocs/maxprocs"

	"github.com/turnout-gateway/turnout-gateway/internal/lineconf"
	"github.com/turnout-gateway/turnout-gateway/internal/linestat"
)

// Version is the gateway release this forwarder was built from.
var Version = "dev"

const enginePath = "github.com/metacubex/mihomo"

// engineVersion is the version of the engine module this binary links.
func engineVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, d := range bi.Deps {
		if d.Path == enginePath {
			if d.Replace != nil && d.Replace.Version != "" {
				return d.Replace.Version
			}
			return d.Version
		}
	}
	return ""
}

type program struct {
	reg *registry
	// mu serializes configuration changes: the management API and SIGHUP
	// can both ask for one.
	mu sync.Mutex
}

// read returns the configuration text the engine and the settings parser
// both work from.
func read(path string, payload []byte) ([]byte, error) {
	if len(payload) != 0 {
		return payload, nil
	}
	if path == "" {
		path = C.Path.Config()
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(buf) == 0 {
		return nil, fmt.Errorf("configuration file %s is empty", path)
	}
	return buf, nil
}

// load is the only way a configuration reaches the engine in this program.
func (p *program) load(path string, payload []byte) (*config.Config, *liveSet, error) {
	buf, err := read(path, payload)
	if err != nil {
		return nil, nil, err
	}
	set, err := lineconf.Parse(buf)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := executor.ParseWithBytes(buf)
	if err != nil {
		return nil, nil, err
	}
	return cfg, &liveSet{settings: set, groups: wrap(cfg, set, p.reg)}, nil
}

func (p *program) reload(path string, payload []byte, force, withRoute bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg, live, err := p.load(path, payload)
	if err != nil {
		return err
	}
	if withRoute {
		hub.ApplyConfig(cfg)
	} else {
		executor.ApplyConfig(cfg, force)
	}
	p.reg.adopt(live)
	return nil
}

func reject(w http.ResponseWriter, r *http.Request, status int, msg string) {
	render.Status(r, status)
	render.JSON(w, r, render.M{"message": msg})
}

// putConfigs stands in for the engine's PUT /configs. It takes the same
// request and gives the same answers; the difference is that it goes through
// load.
func (p *program) putConfigs(w http.ResponseWriter, r *http.Request) {
	req := struct {
		Path    string `json:"path"`
		Payload string `json:"payload"`
	}{}
	if err := render.DecodeJSON(r.Body, &req); err != nil {
		reject(w, r, http.StatusBadRequest, "Body invalid")
		return
	}
	if req.Payload == "" && req.Path != "" {
		if !filepath.IsAbs(req.Path) {
			reject(w, r, http.StatusBadRequest, "path is not a absolute path")
			return
		}
		if !C.Path.IsSafePath(req.Path) {
			reject(w, r, http.StatusBadRequest, C.Path.ErrNotSafePath(req.Path).Error())
			return
		}
	}
	if err := p.reload(req.Path, []byte(req.Payload), r.URL.Query().Get("force") == "true", false); err != nil {
		reject(w, r, http.StatusBadRequest, err.Error())
		return
	}
	render.NoContent(w, r)
}

// noUpgrade refuses the engine's self-upgrade, which would replace this
// binary with a stock release.
func noUpgrade(w http.ResponseWriter, r *http.Request) {
	reject(w, r, http.StatusForbidden, "this forwarder is upgraded by redeploying the gateway")
}

func (p *program) routes(r chi.Router) {
	r.Put("/configs", p.putConfigs)
	r.Post("/upgrade", noUpgrade)
	r.Post("/upgrade/", noUpgrade)
	r.Get(linestat.Path, func(w http.ResponseWriter, r *http.Request) {
		render.JSON(w, r, p.reg.snapshot())
	})
}

// Main runs the forwarder with the engine's command line and returns the
// process exit code.
func Main(args []string, stdout io.Writer) int {
	// The engine resolves names itself. Anything reaching the system
	// resolver is a bug that would leak queries, so it ends the process, as
	// the stock binary does.
	net.DefaultResolver.PreferGo = true
	net.DefaultResolver.Dial = func(context.Context, string, string) (net.Conn, error) {
		buf := make([]byte, 1<<20)
		fmt.Fprintf(os.Stderr, "panic: should never be called\n\n%s", buf[:runtime.Stack(buf, true)])
		os.Exit(2)
		return nil, nil
	}
	_, _ = maxprocs.Set(maxprocs.Logger(func(string, ...any) {}))
	if v := engineVersion(); v != "" {
		C.Version = v
	}

	fs := flag.NewFlagSet("mihomo", flag.ContinueOnError)
	home := fs.String("d", os.Getenv("CLASH_HOME_DIR"), "set configuration directory")
	file := fs.String("f", os.Getenv("CLASH_CONFIG_FILE"), "specify configuration file")
	version := fs.Bool("v", false, "show current version")
	test := fs.Bool("t", false, "test configuration and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *version {
		// The first line keeps the stock binary's format; tools read the
		// engine version from it.
		fmt.Fprintf(stdout, "Mihomo Meta %s %s %s with %s %s\n", C.Version, runtime.GOOS, runtime.GOARCH, runtime.Version(), C.BuildTime)
		if tags := features.Tags(); len(tags) != 0 {
			fmt.Fprintf(stdout, "Use tags: %s\n", strings.Join(tags, ", "))
		}
		fmt.Fprintf(stdout, "Turnout forwarder %s\n", Version)
		return 0
	}

	cwd, _ := os.Getwd()
	if *home != "" {
		if !filepath.IsAbs(*home) {
			*home = filepath.Join(cwd, *home)
		}
		C.SetHomeDir(*home)
	}
	if *file == "" {
		*file = filepath.Join(C.Path.HomeDir(), C.Path.Config())
	} else if !filepath.IsAbs(*file) {
		*file = filepath.Join(cwd, *file)
	}
	C.SetConfig(*file)
	if err := config.Init(C.Path.HomeDir()); err != nil {
		log.Errorln("Initial configuration directory error: %s", err.Error())
		return 1
	}

	p := &program{reg: newRegistry()}
	if *test {
		if _, _, err := p.load("", nil); err != nil {
			log.Errorln(err.Error())
			fmt.Fprintf(stdout, "configuration file %s test failed\n", C.Path.Config())
			return 1
		}
		fmt.Fprintf(stdout, "configuration file %s test is successful\n", C.Path.Config())
		return 0
	}

	route.Register(p.routes)
	if err := p.reload("", nil, true, true); err != nil {
		log.Errorln("Parse config error: %s", err.Error())
		return 1
	}
	if updater.GeoAutoUpdate() {
		updater.RegisterGeoUpdater()
	}
	defer executor.Shutdown()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go p.reg.reap(ctx)

	term, hup := make(chan os.Signal, 1), make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGINT, syscall.SIGTERM)
	signal.Notify(hup, syscall.SIGHUP)
	for {
		select {
		case <-term:
			return 0
		case <-hup:
			if err := p.reload("", nil, true, true); err != nil {
				log.Errorln("Parse config error: %s", err.Error())
			}
		}
	}
}
