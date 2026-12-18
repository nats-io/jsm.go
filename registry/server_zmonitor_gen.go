package registry

import (
	"github.com/nats-io/jsm.go/api/server/zmonitor"
)

func init() {
	RegisterTypeFactory("io.nats.server.monitor.v1.health_status", func() any { return &zmonitor.HealthStatusV1{} })
	RegisterTypeFactory("io.nats.server.monitor.v1.healthz_options", func() any { return &zmonitor.HealthzOptionsV1{} })
	RegisterTypeFactory("io.nats.server.monitor.v1.varz", func() any { return &zmonitor.VarzV1{} })
}
