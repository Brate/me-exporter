package collector

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"io"
	"me_exporter/Me"
	"me_exporter/config"
	"net"
	"net/http"
	netUrl "net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	namespace       = "me"
	invalid_session = "invalid session"
)

// Timeouts for requests to the ME controllers. Tests make them shorter.
var (
	dialTimeout           = 5 * time.Second
	responseHeaderTimeout = 15 * time.Second
	requestTimeout        = 20 * time.Second
)

var (
	factories           = make(map[string]factoryType)
	coletoresInstancia  = make(map[string]*MeCollector)
	mutexInitInstancias = sync.Mutex{}
)

type factoryType func(me *MeMetrics, logger log.Logger) (Coletor, error)
type Coletor interface {
	Update(ctx context.Context, ch chan<- prometheus.Metric) error
}
type descMétrica struct {
	tipo prometheus.ValueType
	desc *prometheus.Desc
}

func registerCollector(name string, factory factoryType) {
	factories[name] = factory
}
func (d *descMétrica) mustNewConstMetric(v float64, labels ...string) prometheus.Metric {
	m, err := prometheus.NewConstMetric(d.desc, d.tipo, v, labels...)
	if err != nil {
		panic(err)
	}
	return m
}
func NewDescritor(name string, help string, labels []string) *prometheus.Desc {
	return prometheus.NewDesc(name, help, labels, nil)
}
func NomeMetrica(subsystem string, name string) string {
	return prometheus.BuildFQName(namespace, subsystem, name)
}

type MeMetrics struct {
	baseUrl  string
	instance string
	client   *http.Client

	// mu guards sessionKey. loginMu lets only one login run at a time.
	mu         sync.Mutex
	sessionKey string
	loginMu    sync.Mutex

	logger log.Logger
}

func NewMeMetrics(instance string, logger log.Logger) (me *MeMetrics) {
	me = &MeMetrics{logger: logger, instance: instance}

	aEntry := config.FindAuth(instance)
	if aEntry == nil {
		_ = level.Error(logger).Log("msg", "Erro no aEntry:", aEntry)
		me.client = newClient(false)
		return
	}
	me.client = newClient(aEntry.DisableKeepAlive)

	// The first Collect logs in (see ensureSession).
	me.baseUrl = aEntry.Url
	return
}

func (meMetrics *MeMetrics) getSessionKey() string {
	meMetrics.mu.Lock()
	defer meMetrics.mu.Unlock()
	return meMetrics.sessionKey
}

func (meMetrics *MeMetrics) setSessionKey(key string) {
	meMetrics.mu.Lock()
	defer meMetrics.mu.Unlock()
	meMetrics.sessionKey = key
}

// invalidateSession clears the session key only if it is still the key that
// failed. A key from a newer login stays valid.
func (meMetrics *MeMetrics) invalidateSession(key string) {
	meMetrics.mu.Lock()
	cleared := key != "" && meMetrics.sessionKey == key
	if cleared {
		meMetrics.sessionKey = ""
	}
	meMetrics.mu.Unlock()
	if cleared {
		_ = level.Warn(meMetrics.logger).Log("instance", meMetrics.instance,
			"msg", "ME rejected the session key, next scrape logs in again")
	}
}

// ensureSession logs in if there is no session key. Only one login runs at a
// time. Concurrent scrapes wait for it and then use the same key.
func (meMetrics *MeMetrics) ensureSession(ctx context.Context) error {
	if meMetrics.getSessionKey() != "" {
		return nil
	}
	meMetrics.loginMu.Lock()
	defer meMetrics.loginMu.Unlock()
	if meMetrics.getSessionKey() != "" {
		return nil
	}
	aEntry := config.FindAuth(meMetrics.instance)
	if aEntry == nil || meMetrics.baseUrl == "" {
		return fmt.Errorf("no auth entry for %v", meMetrics.instance)
	}
	return meMetrics.Login(ctx, *aEntry)
}

type MeCollector struct {
	instance  string
	me        *MeMetrics
	Coletores map[string]Coletor
	logger    log.Logger

	inFlight   atomic.Int32
	errorCount atomic.Uint64
}

func NewMECollectors(instancia string, me *MeMetrics, logger log.Logger) (*MeCollector, error) {
	mutexInitInstancias.Lock()
	defer mutexInitInstancias.Unlock()

	col, ok := coletoresInstancia[instancia]
	if ok && len(col.Coletores) > 0 {
		return col, nil
	}

	coletores, err := newColetores(me, logger)
	if err != nil {
		_ = level.Error(logger).Log("msg", "Erro ao criar coletores",
			"error", err)
		return nil, err
	}
	coletores.instance = instancia
	coletoresInstancia[instancia] = coletores
	return coletores, nil
}
func newColetores(me *MeMetrics, logger log.Logger) (*MeCollector, error) {
	lColetores := make(map[string]Coletor)

	for name, factory := range factories {
		c, err := factory(me, log.With(logger, "coletor", name))
		if err != nil {
			return nil, err
		}
		lColetores[name] = c
	}

	return &MeCollector{me: me, Coletores: lColetores, logger: logger}, nil
}
func FlushMECollectors() {
	mutexInitInstancias.Lock()
	defer mutexInitInstancias.Unlock()

	coletoresInstancia = make(map[string]*MeCollector)
}

// Collect runs a scrape with no deadline other than the client timeouts.
// The HTTP handler uses ForScrape to give each scrape its deadline.
func (c *MeCollector) Collect(ch chan<- prometheus.Metric) {
	c.collect(context.Background(), ch)
}

// ForScrape returns a collector for one scrape. Requests to the controller
// stop when ctx ends, and collectors that did not start yet are skipped.
func (c *MeCollector) ForScrape(ctx context.Context) prometheus.Collector {
	return scrape{c: c, ctx: ctx}
}

type scrape struct {
	c   *MeCollector
	ctx context.Context
}

func (s scrape) Describe(chan<- *prometheus.Desc)    {}
func (s scrape) Collect(ch chan<- prometheus.Metric) { s.c.collect(s.ctx, ch) }

var (
	upDesc = NewDescritor(NomeMetrica("", "up"),
		"1 if the exporter logged in and at least one collector got data from the controller.", nil)
	scrapeDurationDesc = NewDescritor(NomeMetrica("scrape", "duration_seconds"),
		"Duration of the scrape.", nil)
	collectorSuccessDesc = NewDescritor(NomeMetrica("scrape", "collector_success"),
		"1 if the collector got data in this scrape.", []string{"collector"})
	collectorDurationDesc = NewDescritor(NomeMetrica("scrape", "collector_duration_seconds"),
		"Duration of the collector in this scrape.", []string{"collector"})
	scrapeErrorsDesc = NewDescritor(NomeMetrica("scrape", "errors_total"),
		"Collector runs that failed since the exporter started, also from timeouts.", nil)
	inFlightDesc = NewDescritor(NomeMetrica("scrape", "in_flight"),
		"Scrapes of this target that run now, this one included.", nil)
)

func (c *MeCollector) collect(ctx context.Context, ch chan<- prometheus.Metric) {
	inFlight := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	ch <- prometheus.MustNewConstMetric(inFlightDesc, prometheus.GaugeValue, float64(inFlight))

	scrapeStart := time.Now()
	loggedIn := false
	if c.me != nil {
		if err := c.me.ensureSession(ctx); err != nil {
			_ = level.Error(c.logger).Log("instance", c.instance,
				"msg", "Login error on ME", "error", err)
		} else {
			loggedIn = true
		}
	}

	// Run the collectors one at a time, so one scrape sends one request at a time.
	succeeded := 0
	for name, col := range c.Coletores {
		start := time.Now()
		err := ctx.Err()
		if err == nil {
			err = col.Update(ctx, ch)
		}
		elapsed := time.Since(start)

		success := 1.0
		if err != nil {
			success = 0
			c.errorCount.Add(1)
			keyvals := []interface{}{"instance", c.instance, "collector", name,
				"msg", "Error on collector", "error", err}
			if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
				keyvals = append(keyvals, "timeout", true)
			}
			_ = level.Error(c.logger).Log(keyvals...)
		} else {
			succeeded++
		}
		ch <- prometheus.MustNewConstMetric(collectorSuccessDesc, prometheus.GaugeValue, success, name)
		ch <- prometheus.MustNewConstMetric(collectorDurationDesc, prometheus.GaugeValue, elapsed.Seconds(), name)
	}
	scrapeDuration := time.Since(scrapeStart)

	up := 0.0
	if loggedIn && succeeded > 0 {
		up = 1
	}
	ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, up)
	ch <- prometheus.MustNewConstMetric(scrapeDurationDesc, prometheus.GaugeValue, scrapeDuration.Seconds())
	ch <- prometheus.MustNewConstMetric(scrapeErrorsDesc, prometheus.CounterValue, float64(c.errorCount.Load()))

	_ = level.Info(c.logger).Log("instance", c.instance,
		"msg", "Scrape completed", "duration", scrapeDuration, "up", up)

	// Do not replace c.Coletores here: other scrapes can read it now.
	// An invalid session clears the session key, and the next scrape logs in.
}

func isTimeout(err error) bool {
	var urlError *netUrl.Error
	return errors.As(err, &urlError) && urlError.Timeout()
}

func (c *MeCollector) Describe(_ chan<- *prometheus.Desc) {

}

// _-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-
// ME API Calls

// redactLoginError removes the login URL and the login hash from an error.
// Go puts the request URL in *url.Error, and that URL contains the hash.
func redactLoginError(err error, loginURL, hash string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var uerr *netUrl.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		msg = uerr.Err.Error()
		if uerr.Op != "" {
			msg = uerr.Op + ": " + msg
		}
	}
	if loginURL != "" {
		msg = strings.ReplaceAll(msg, loginURL, "<redacted>")
	}
	if hash != "" {
		msg = strings.ReplaceAll(msg, hash, "<redacted>")
	}
	return msg
}

func (meMetrics *MeMetrics) Login(ctx context.Context, instance config.AuthEntry) (err error) {
	if meMetrics.getSessionKey() != "" {
		return
	}

	url := fmt.Sprintf("%v/login/%v", meMetrics.baseUrl,
		instance.Hash)
	req, err := meMetrics.Me4Request(ctx, url)
	if err != nil {
		err = fmt.Errorf("request error: %s", redactLoginError(err, url, instance.Hash))
		_ = level.Error(meMetrics.logger).Log("msg", "Erro ao criar request", "error", err)
		return
	}

	resp, err := meMetrics.client.Do(req)
	if err != nil {
		return errors.Errorf("request error: %s", redactLoginError(err, url, instance.Hash))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	httpLogin := struct {
		Status []Me.Status `json:"status"`
	}{}
	err = json.Unmarshal(body, &httpLogin)
	if err != nil {
		_ = level.Error(meMetrics.logger).Log("msg", "unmarshal error", "error", err)
		return err
	}

	switch httpLogin.Status[0].ResponseTypeNumeric {
	case 0:
		meMetrics.setSessionKey(httpLogin.Status[0].Response)
		_ = level.Info(meMetrics.logger).Log("instance", meMetrics.instance, "msg", "Login on ME succeeded")
	case 1:
		// TODO: Testar problemas de login
		meMetrics.setSessionKey("")
		err = fmt.Errorf("erro ao logar em %v", instance.Instance)
	}

	return
}

func (meMetrics *MeMetrics) ServiceTag(ctx context.Context) (result []Me.ServiceTagInfo, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/service-tag-info", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4ServiceTagInfoFrom(body)
}
func (meMetrics *MeMetrics) CacheSettings(ctx context.Context) (result []Me.SystemCacheSettings, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/cache-parameters", meMetrics.baseUrl)

	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4CacheSettingsFrom(body)
}
func (meMetrics *MeMetrics) DiskGroupStatistics(ctx context.Context) (result []Me.DiskGroupStatistics, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/disk-group-statistics", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4DiskGroupStatisticsFrom(body)
}
func (meMetrics *MeMetrics) DiskGroups(ctx context.Context) (result []Me.Disk, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/disk-groups", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4DiskGroupsFrom(body)
}
func (meMetrics *MeMetrics) DiskStatistics(ctx context.Context) (result []Me.DiskStatistic, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/disk-statistics", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4DiskStatisticsFrom(body)
}
func (meMetrics *MeMetrics) Disks(ctx context.Context) (result []Me.Drives, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/disks", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4DisksFrom(body)
}
func (meMetrics *MeMetrics) Enclosures(ctx context.Context) (result []Me.Enclosure, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/enclosures", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4EnclosuresFrom(body)
}
func (meMetrics *MeMetrics) ExpanderStatus(ctx context.Context) (result []Me.SasStatusControllerA, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/expander-status", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4ExpanderStatusFrom(body)
}
func (meMetrics *MeMetrics) Fans(ctx context.Context) (result []Me.Fans, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/fans", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4FansFrom(body)
}
func (meMetrics *MeMetrics) Frus(ctx context.Context) (result []Me.EnclosureFru, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/frus", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4FrusFrom(body)
}
func (meMetrics *MeMetrics) Pools(ctx context.Context) (result []Me.Pools, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/pools", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	// Corrige JSON mal formado:
	// duas ocorrencias de disk-groups no mesmo objeto

	regex := regexp.MustCompile(`"disk-groups":(\s*\d+)`)
	body = regex.ReplaceAll(body, []byte(`"disk-groups-count":$1`))

	return Me.NewMe4PoolsFrom(body)
}
func (meMetrics *MeMetrics) PoolsStatistics(ctx context.Context) (result []Me.PoolStatistics, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/pool-statistics", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4PoolStatisticsFrom(body)
}
func (meMetrics *MeMetrics) Ports(ctx context.Context) (result []Me.Ports, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/ports", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4PortsFrom(body)
}
func (meMetrics *MeMetrics) PortStatistics(ctx context.Context) (result []Me.HostPortStatistics, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf("invalid session")
	}

	url := fmt.Sprintf("%v/show/host-port-statistics", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return nil, errors.Errorf("request error: %s", err)
	}

	return Me.NewMe4PortStatisticsFrom(body)
}
func (meMetrics *MeMetrics) SensorStatus(ctx context.Context) (result []Me.SensorStatus, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/sensor-status", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4SensorStatusFrom(body)
}
func (meMetrics *MeMetrics) ControllerStatistics(ctx context.Context) (result []Me.ControllerStatistics, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/controller-statistics/both", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4ControllerStatisticsFrom(body)
}
func (meMetrics *MeMetrics) Volumes(ctx context.Context) (result []Me.Volumes, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/volumes", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4VolumesFrom(body)
}
func (meMetrics *MeMetrics) VolumeStatistics(ctx context.Context) (result []Me.VolumeStatistics, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/volume-statistics", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4VolumeStatisticsFrom(body)
}
func (meMetrics *MeMetrics) TierStatistics(ctx context.Context) (result []Me.TierStatistics, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/tier-statistics/tier/all", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4TierStatisticsFrom(body)
}
func (meMetrics *MeMetrics) Tiers(ctx context.Context) (result []Me.Tiers, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/tiers/tier/all", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4TiersFrom(body)
}
func (meMetrics *MeMetrics) UnwritableCache(ctx context.Context) (result []Me.UnwritableCache, err error) {
	if meMetrics.getSessionKey() == "" {
		return nil, fmt.Errorf(invalid_session)
	}

	url := fmt.Sprintf("%v/show/unwritable-cache", meMetrics.baseUrl)
	body, err := meMetrics.ClientDo(ctx, url)
	if err != nil {
		return
	}

	return Me.NewMe4UnwritableCacheFrom(body)
}

// Me4Request _-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-_-
// Helpers
func (meMetrics *MeMetrics) Me4Request(ctx context.Context, url string) (req *http.Request, err error) {
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	req.Header.Add("dataType", "json")
	if key := meMetrics.getSessionKey(); key != "" {
		req.Header.Add("sessionKey", key)
	}
	return
}

// newClient makes the HTTP client for one target. No request can hang
// forever, and idle connections close before the controller drops them.
// MaxConnsPerHost caps the connections that overlapping scrapes can open.
func newClient(disableKeepAlive bool) *http.Client {
	return &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   dialTimeout,
			ResponseHeaderTimeout: responseHeaderTimeout,
			IdleConnTimeout:       30 * time.Second,
			MaxIdleConnsPerHost:   2,
			MaxConnsPerHost:       4,
			DisableKeepAlives:     disableKeepAlive,
			TLSClientConfig:       &tls.Config{InsecureSkipVerify: true},
		},
	}
}
func (meMetrics *MeMetrics) ClientDo(ctx context.Context, urlMe string) ([]byte, error) {
	req, err := meMetrics.Me4Request(ctx, urlMe)
	if err != nil {
		_ = level.Error(meMetrics.logger).Log("msg", "Erro ao criar request", "error", err)
		return nil, err
	}

	resp, err := meMetrics.client.Do(req)
	if err != nil {
		//_ = level.Error(meMetrics.logger).Log("msg", "request error", "error", err)
		return nil, err
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			_ = level.Error(meMetrics.logger).Log("msg", "body.Close error", "error", err)
		}
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	if isInvalidSession(body) {
		meMetrics.invalidateSession(req.Header.Get("sessionKey"))
		return nil, fmt.Errorf(invalid_session)
	}

	return body, nil
}

// isInvalidSession tells if the ME status block rejects the session key.
func isInvalidSession(body []byte) bool {
	// Quick check first, so most bodies are not decoded two times.
	if !bytes.Contains(body, []byte("nvalid session")) {
		return false
	}
	reply := struct {
		Status []Me.Status `json:"status"`
	}{}
	if json.Unmarshal(body, &reply) != nil {
		return false
	}
	for _, st := range reply.Status {
		if st.ResponseTypeNumeric != 0 &&
			strings.Contains(strings.ToLower(st.Response), "invalid session") {
			return true
		}
	}
	return false
}
