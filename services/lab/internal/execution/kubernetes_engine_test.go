//go:build kubernetes

package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"qslate/services/lab/internal/domain"
	"qslate/services/lab/internal/service"
	"strings"
	"testing"
	"time"
)

// Opt-in: runs the real simulator image through the Kubernetes runner, in the
// cluster of the current kubeconfig, with repository-owned fixtures only.
//
//	SIMULATOR_K8S_IMAGE=ghcr.io/qslate/simulator@sha256:...  (digest-pinned)
//	SIMULATOR_K8S_NAMESPACE=<existing namespace, deny-all NetworkPolicy>
//	SIMULATOR_K8S_RUNTIME_CLASS=gvisor  (empty: local-development mode, runc)
//	go test -tags kubernetes -count=1 ./internal/execution
func TestRealPythonEngineThroughKubernetesTransport(t *testing.T) {
	image, namespace := os.Getenv("SIMULATOR_K8S_IMAGE"), os.Getenv("SIMULATOR_K8S_NAMESPACE")
	runtimeClass := os.Getenv("SIMULATOR_K8S_RUNTIME_CLASS")
	if image == "" || namespace == "" {
		t.Fatal("SIMULATOR_K8S_IMAGE and SIMULATOR_K8S_NAMESPACE are required")
	}
	cfg, e := service.LoadConfig("../../config/lab.json")
	if e != nil {
		t.Fatal(e)
	}
	cfg.Execution.Enabled = true
	cfg.Execution.Backend, cfg.Execution.Namespace, cfg.Execution.Image = "kubernetes", namespace, image
	cfg.Execution.RuntimeClass = runtimeClass
	if runtimeClass == "" {
		cfg.Execution.Mode, cfg.Execution.Runtime = "local-development", "runc"
	}
	if e = cfg.Validate(); e != nil {
		t.Fatal(e)
	}
	runner := Kubernetes{Config: cfg}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if e = runner.Preflight(ctx); e != nil {
		t.Fatal(e)
	}
	csv := "Datetime,Open,High,Low,Close,Volume\n"
	for i := 0; i < 30; i++ {
		csv += time.Date(2024, 1, 1, i, 0, 0, 0, time.UTC).Format(time.RFC3339) + ",100,102,99,101,100\n"
	}
	// The strategy itself checks what it must not see or reach.
	source := `from simulator import Strategy
import os, platform, socket
class Trusted(Strategy):
 def on_init(self, ctx):
  # KUBERNETES_SERVICE_HOST is always injected by the kubelet: harmless without a
  # token and without network, both checked below.
  assert os.getenv('DATABASE_URL') is None
  assert not os.path.exists('/var/run/secrets/kubernetes.io'), 'service account token mounted'
  assert os.getenv('EXPECT_GVISOR', '` + runtimeClass + `') == '' or platform.release().endswith('gvisor'), platform.release()
  for host in ('10.43.0.1', '1.1.1.1'):
   try:
    socket.create_connection((host, 443), timeout=2).close()
    raise AssertionError('network reachable: ' + host)
   except OSError:
    pass
 def on_bar(self, ctx):
  ctx.record(price=ctx.price)
  if not ctx.has_position: ctx.buy(usd_amount=1000)
`
	claim := func(src string) domain.Claim {
		c := domain.Claim{ID: domain.ID(), Token: domain.ID(), Frozen: domain.Frozen{Input: domain.RunInput{InitialCapital: "10000", Window: 5}, Source: src, CSV: csv}}
		sum := sha256.Sum256([]byte(src))
		c.Frozen.SourceSHA256 = hex.EncodeToString(sum[:])
		sum = sha256.Sum256([]byte(csv))
		c.Frozen.DatasetSHA256 = hex.EncodeToString(sum[:])
		return c
	}
	cleanup := func(c domain.Claim) {
		if t.Failed() && os.Getenv("SIMULATOR_K8S_KEEP_FAILED") != "" {
			t.Log("kept for inspection: pod", podName(c))
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if e := runner.Cleanup(ctx, c); e != nil {
			t.Error("cleanup:", e)
		}
		out, _ := exec.Command("kubectl", "--namespace", namespace, "get", "pod", podName(c), "--ignore-not-found", "--output", "name").Output()
		if len(strings.TrimSpace(string(out))) > 0 {
			t.Error("pod left behind:", string(out))
		}
	}

	good := claim(source)
	defer cleanup(good)
	progress := 0
	var live json.RawMessage
	start := time.Now()
	result, e := runner.Run(ctx, good, func(v int, equity json.RawMessage) error {
		progress = max(progress, v)
		if equity != nil {
			live = equity
		}
		return nil
	})
	if e != nil || result.Status != "completed" || len(result.Trades) == 0 || len(result.Equity) != 25 || progress == 0 {
		t.Fatalf("real engine: %+v %v, progress %d, logs %q", result, e, progress, result.Logs)
	}
	t.Logf("run completed in %s, progress %d, live equity point %s", time.Since(start).Round(time.Millisecond), progress, live)

	blocked := claim("while True: pass")
	defer cleanup(blocked)
	deadline, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	if _, e = runner.Run(deadline, blocked, func(int, json.RawMessage) error { return nil }); e == nil {
		t.Fatal("infinite strategy ignored deadline")
	}
}
