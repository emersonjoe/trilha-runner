// Command egressd is the sidecar that runs package egress in a run's Docker
// network. The runner builds it into an image from source; nobody runs it by
// hand.
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/emersonjoe/trilha-runner/sandbox/egress"
)

func main() {
	listen := flag.String("listen", ":"+egress.Port, "address to listen on")
	allow := flag.String("allow", "", "destinations, host:port separated by commas")
	flag.Parse()
	destinations, err := egress.ParseList(*allow)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	server := &http.Server{
		Addr:              *listen,
		Handler:           &egress.Proxy{Policy: egress.NewPolicy(destinations), Log: os.Stdout},
		ReadHeaderTimeout: 30 * time.Second,
	}
	fmt.Fprintf(os.Stderr, "egressd: listening on %s, allowing %v\n", *listen, destinations)
	if err := server.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
