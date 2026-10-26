package collector

import (
	"context"
	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
)

type serviceTagInfo struct {
	meSession   *MeMetrics
	enclosureID descMétrica
	logger      log.Logger
}

func init() {
	registerCollector("service_tag_info", NewServiceTagInfoCollector)
}

func NewServiceTagInfoCollector(me *MeMetrics, logger log.Logger) (Coletor, error) {
	return &serviceTagInfo{
		meSession: me,
		enclosureID: descMétrica{prometheus.GaugeValue,
			NewDescritor(
				NomeMetrica("enclosure", "id"),
				"Enclosure ID", []string{"service_tag"},
			),
		},
		logger: logger,
	}, nil

}

func (s serviceTagInfo) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	items, err := s.meSession.ServiceTag(ctx)
	if err != nil {
		return err
	}

	for _, sti := range items {
		ch <- prometheus.MustNewConstMetric(s.enclosureID.desc, s.enclosureID.tipo,
			float64(sti.EnclosureID), sti.ServiceTag)
	}

	return nil
}
