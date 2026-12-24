// Command forwarder is the gateway's forwarding program. It is installed
// under the engine's name and takes the engine's command line.
package main

import (
	"os"

	"github.com/turnout-gateway/turnout-gateway/internal/forwarder"
)

func main() {
	os.Exit(forwarder.Main(os.Args[1:], os.Stdout))
}
