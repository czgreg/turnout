# License of the forwarder

The rest of this repository is under the MIT license in the repository root.
This package and `cmd/forwarder` are different: they link
[mihomo](https://github.com/MetaCubeX/mihomo), which is licensed under
GPL-3.0. A binary built from `cmd/forwarder` is therefore a combined work and
is distributed under GPL-3.0 as a whole.

What that means in practice:

- The source files in `internal/forwarder` and `cmd/forwarder` are offered
  under GPL-3.0-or-later.
- Whoever receives a forwarder binary is entitled to its complete
  corresponding source: this repository at the commit it was built from, plus
  the module versions pinned in `go.mod`.
- `cmd/gateway`, `cmd/healthwatch` and every other package stay MIT. They
  must not import this package or the engine. `internal/forwarder/isolation_test.go`
  fails the build when they do.

The two programs talk only through the engine's configuration file and its
management API over a local socket, which keeps them separate works.
