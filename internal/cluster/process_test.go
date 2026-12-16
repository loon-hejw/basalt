package cluster

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hejw/basalt/internal/rpc"
)

func TestInteractiveAdmissionChecksWorkerAndGuest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offer  bool
		result observation
		status int
	}{
		{"previous worker", false, observation{}, 409},
		{"previous guest", true, observation{Error: "unknown tool"}, 409},
		{"current guest", true, observation{Result: &rpc.Result{Stdout: rpc.ProcessCapability}}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			w := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var cmd command
				if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil || cmd.Tool.Op != rpc.OpProcessCapabilities {
					t.Errorf("capability request %+v, %v", cmd.Tool, err)
				}
				calls.Add(1)
				jsonReply(w, 200, tc.result)
			}))
			defer w.Close()
			s := server{cfg: ServerConfig{Workers: map[string]string{"worker": w.URL}}, clients: map[string]*http.Client{"worker": w.Client()}}
			s.reportChanged("worker", Report{Backends: map[string]Offer{"microvm": {Processes: tc.offer}}})
			err := s.requireProcessSupport(t.Context(), Task{Node: "worker", Spec: Spec{Driver: "microvm"}}, rpc.OpProcessStart)
			if tc.status == 200 && err != nil || tc.status != 200 && (err == nil || asAPIError(err).code != tc.status) {
				t.Fatalf("admission returned %v, expected HTTP %d", err, tc.status)
			}
			if tc.offer != (calls.Load() == 1) {
				t.Errorf("capability probes %d, worker advertised processes %v", calls.Load(), tc.offer)
			}
		})
	}
}

func TestTerminalRejectsCrossOriginHandshake(t *testing.T) {
	r := httptest.NewRequest("GET", "https://controller.example/v1/sandboxes/id/processes/pid/attach", nil)
	r.Header.Set("Origin", "https://workload.example")
	r.Header.Set("Upgrade", "websocket")
	err := new(server).attachProcess(httptest.NewRecorder(), r, Principal{})
	if err == nil || asAPIError(err).code != http.StatusForbidden {
		t.Fatalf("foreign terminal origin: %v", err)
	}
}
