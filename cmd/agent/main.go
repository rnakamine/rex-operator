// Command agent runs beside the Rex server in a RexSession Pod and serves its
// activity at /status for the operator.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rnakamine/rex-operator/internal/agent"
)

func main() {
	var (
		listen    = flag.String("listen", ":7298", "HTTP address for /status")
		server    = flag.String("rex-server", "unix:///run/rex/server.sock", "Rex server address")
		rexBin    = flag.String("rex-binary", "rex", "path of the rex binary")
		interval  = flag.Duration("interval", 10*time.Second, "how often to poll the Rex server")
		tsSocket  = flag.String("tailscaled-socket", "", "tailscaled LocalAPI socket, to report the tailnet name")
		logFormat = flag.String("log-format", "text", "text or json")
	)
	flag.Parse()

	var handler slog.Handler = slog.NewTextHandler(os.Stderr, nil)
	if *logFormat == "json" {
		handler = slog.NewJSONHandler(os.Stderr, nil)
	}
	log := slog.New(handler)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	obs := agent.NewObserver(agent.CLI{Binary: *rexBin, Server: *server})
	if *tsSocket != "" {
		obs.Tailnet = agent.TailnetName(*tsSocket)
	}

	go func() {
		t := time.NewTicker(*interval)
		defer t.Stop()
		wasUp := true
		for {
			obs.Poll(ctx)
			st := obs.Status()
			if st.ServerUp != wasUp {
				log.Info("rex server reachability changed", "up", st.ServerUp, "error", st.Error)
				wasUp = st.ServerUp
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(obs.Status())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Info("agent listening", "addr", *listen, "rex-server", *server)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("serve", "error", err)
		os.Exit(1)
	}
}
