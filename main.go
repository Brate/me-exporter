package main

import (
	"flag"
	"fmt"
	"github.com/go-kit/log/level"
	"github.com/gorilla/mux"
	"github.com/prometheus/common/promlog"
	"me_exporter/app"
	"me_exporter/collector"
	"me_exporter/config"
	"net/http"
	"os"
	"os/signal"
	"syscall"
)

var (
	sha1ver string
	Version = "1.0.0"
)

func main() {
	if len(os.Args) > 1 && isCLICommand(os.Args[1:]) {
		os.Exit(runCLI(os.Args[1:], newStdTerm(os.Stdin, os.Stderr), os.Getenv, os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "hash" {
		if err := runHash(os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}

	flag.Parse()
	config.LoadConfig()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGHUP)

	go func() {
		for {
			sig := <-sigs
			switch sig {
			case syscall.SIGHUP:
				config.LoadConfig()
				collector.FlushMECollectors()
			}
		}
	}()

	logger := promlog.New(&promlog.Config{})
	controller := app.NewMetricsController(logger)

	router := mux.NewRouter()
	router.HandleFunc("/metrics", controller.Handler).Methods(http.MethodGet)
	_ = level.Info(logger).Log("msg", fmt.Sprintf("Listening on %s", *config.ListenAddress))
	err := http.ListenAndServe(*config.ListenAddress, router)
	if err != nil {
		_ = level.Error(logger).Log("msg", "Error starting HTTP server", "err", err)
		return
	}
}
