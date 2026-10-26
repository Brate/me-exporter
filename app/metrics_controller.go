package app

import (
	"context"
	"fmt"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"me_exporter/app/helpers"
	"me_exporter/collector"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

var (
	mcMap = make(map[string]metricsCollector)
	// mcMu guards mcMap. Concurrent HTTP handlers read and write it.
	mcMu sync.Mutex
)

type metricsCollector struct {
	Instance  string
	meMetrics *collector.MeMetrics
	collector *collector.MeCollector

	logger log.Logger
}

type MetricsController struct {
	logger log.Logger
}

func NewMetricsController(logger log.Logger) *MetricsController {
	return &MetricsController{
		logger: logger,
	}
}

func (m *MetricsController) Handler(w http.ResponseWriter, r *http.Request) {
	params := r.URL.Query()
	target := params.Get("target")

	if err := validateIP(target); err != nil {
		helpers.RespondError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := scrapeContext(r)
	defer cancel()

	col := getMetricsCollector(target, m.logger)
	registry := prometheus.NewRegistry()
	err := registry.Register(col.collector.ForScrape(ctx))
	if err != nil {
		_ = level.Error(m.logger).Log("msg", "Couldn't register collector:", "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(fmt.Sprintf("Couldn't register collector: %s", err)))
		return
	}

	gatherers := prometheus.Gatherers{
		prometheus.DefaultGatherer,
		registry,
	}

	h := promhttp.InstrumentMetricHandler(
		registry,
		promhttp.HandlerFor(gatherers,
			promhttp.HandlerOpts{
				ErrorHandling: promhttp.ContinueOnError,
			}),
	)
	h.ServeHTTP(w, r)
}

// scrapeTimeoutOffset leaves time to send the response before Prometheus stops waiting.
const scrapeTimeoutOffset = 500 * time.Millisecond

// defaultScrapeTimeout applies when the request has no Prometheus timeout header,
// for example a manual curl. It is the Prometheus default.
const defaultScrapeTimeout = 10 * time.Second

// scrapeContext ends the scrape a little before Prometheus gives up on it, or
// when the client disconnects.
func scrapeContext(r *http.Request) (context.Context, context.CancelFunc) {
	timeout := defaultScrapeTimeout
	if v, err := strconv.ParseFloat(r.Header.Get("X-Prometheus-Scrape-Timeout-Seconds"), 64); err == nil && v > 0 {
		timeout = time.Duration(v * float64(time.Second))
	}
	if timeout > 2*scrapeTimeoutOffset {
		timeout -= scrapeTimeoutOffset
	}
	return context.WithTimeout(r.Context(), timeout)
}

func getMetricsCollector(ipStr string, logger log.Logger) metricsCollector {
	mcMu.Lock()
	defer mcMu.Unlock()

	mc, ok := mcMap[ipStr]
	if ok && len(mc.collector.Coletores) > 0 {
		return mc
	}
	metrics := collector.NewMeMetrics(ipStr, logger)
	col, _ := collector.NewMECollectors(ipStr, metrics, logger)
	mcMap[ipStr] = metricsCollector{
		Instance:  ipStr,
		collector: col,
		meMetrics: metrics,
		logger:    logger,
	}

	return mcMap[ipStr]
}
func validateIP(ipStr string) error {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return fmt.Errorf("not a valid IP")
	}
	if ip.To4() != nil {
		return nil
	}
	if ip.To16() != nil {
		return nil
	}

	return fmt.Errorf("not a valid IP")
}
