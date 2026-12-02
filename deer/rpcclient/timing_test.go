package rpcclient

import (
	"testing"
	"time"

	"github.com/hmlax/muskdeer/deer/nacos"
	"github.com/hmlax/muskdeer/deer/testcert"
	health "google.golang.org/grpc/health/grpc_health_v1"
)

func TestOptionalCallTimingSurvivesRealFactoryWithoutReplayingOrChangingReply(t *testing.T) {
	ca := testcert.New(t)
	probe := &poolProbe{
		status:  health.HealthCheckResponse_SERVING,
		timings: make(chan CallTiming, 2),
	}
	address, _ := poolNode(t, ca, "127.0.0.1:0", probe)
	d := &poolDiscovery{instances: []nacos.Instance{{
		Service: "execution.grpc",
		ID:      "execution-one",
		Address: address,
		Version: "v1",
	}}}
	f := poolFactory(t, ca, d)
	client := poolClient(t, f, "execution-one")
	started := time.Now()
	reply, err := client.Check(WithCallTiming(t.Context()), &health.HealthCheckRequest{})
	if err != nil || reply.GetStatus() != health.HealthCheckResponse_SERVING {
		t.Fatalf("diagnostic changed RPC result: %v %v", reply, err)
	}
	got := <-probe.timings
	if got.Started.Before(started) || got.Admitted.Before(got.Started) || got.Ready.Before(got.Admitted) || got.Ready.After(time.Now()) {
		t.Fatalf("admission/setup timing lost: %+v", got)
	}
	poolCheck(t, client, health.HealthCheckResponse_SERVING)
	if got := <-probe.timings; !got.Started.IsZero() || probe.calls.Load() != 2 {
		t.Fatal("unmarked call emitted timing or a request replayed")
	}
}
