package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"qslate/services/lab/internal/domain"
	"qslate/services/lab/internal/service"
	"strconv"
	"strings"
	"time"
)

// Kubernetes runs each claim in its own pod, the cluster equivalent of the Docker
// runner: same image, same limits, same stdin/stdout protocol. It drives kubectl
// (in-cluster credentials of the worker's ServiceAccount) like Docker drives the
// docker CLI, so the worker needs no Kubernetes client library.
//
// What the pod cannot reach is enforced by the cluster, not here: the namespace has
// a deny-all NetworkPolicy, a ResourceQuota and Pod Security "restricted" (see
// QSlate-Infra). Kubernetes has no per-pod process limit: PIDs is only enforced
// node-wide (kubelet pod-max-pids).
type Kubernetes struct {
	Config  service.Config
	imageID string
}

// Runner is what the worker needs from an execution backend.
type Runner interface {
	Preflight(ctx context.Context) error
	ImageID() string
	Run(ctx context.Context, c domain.Claim, progress func(int, json.RawMessage) error) (domain.Result, error)
	Cleanup(ctx context.Context, c domain.Claim) error
}

var (
	_ Runner = (*Docker)(nil)
	_ Runner = (*Kubernetes)(nil)
)

func (k *Kubernetes) kubectl(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "kubectl", append([]string{"--namespace", k.Config.Execution.Namespace}, args...)...)
}

func (k *Kubernetes) Preflight(ctx context.Context) error {
	e := k.Config.Execution
	if !e.Enabled {
		return domain.ErrUnavailable
	}
	for _, verb := range [][]string{{"create", "pods"}, {"create", "pods/attach"}, {"delete", "pods"}} {
		b, err := k.kubectl(ctx, "auth", "can-i", verb[0], verb[1]).Output()
		if err != nil || strings.TrimSpace(string(b)) != "yes" {
			return fmt.Errorf("cannot %s %s in namespace %s", verb[0], verb[1], e.Namespace)
		}
	}
	// Isolated mode: the image is pinned by digest (validated by the config), so its
	// identity is known without pulling it. Local mode may use a tag.
	if at := strings.LastIndex(e.Image, "@"); at >= 0 {
		k.imageID = e.Image[at+1:]
	} else {
		k.imageID = e.Image
	}
	return nil
}

func (k *Kubernetes) ImageID() string { return k.imageID }

// podName is derived from the claim, so Cleanup finds exactly this claim's pod.
// Claim IDs are base64url, which pod names and label values cannot hold.
func podName(c domain.Claim) string {
	sum := sha256.Sum256([]byte(c.ID + "." + c.Token))
	return "lab-run-" + hex.EncodeToString(sum[:20])
}

func (k *Kubernetes) pod(c domain.Claim) map[string]any {
	e := k.Config.Execution
	memory := strconv.Itoa(e.MemoryMB) + "Mi"
	// CPU is capped like "docker --cpus" but only lightly reserved, so a run can be
	// scheduled on a small node; memory is reserved in full (request = limit).
	limits := map[string]any{"cpu": strconv.Itoa(e.CPUs), "memory": memory, "ephemeral-storage": "64Mi"}
	requests := map[string]any{"cpu": "100m", "memory": memory, "ephemeral-storage": "64Mi"}
	spec := map[string]any{
		"restartPolicy":                 "Never",
		"activeDeadlineSeconds":         e.TimeoutSeconds + 30,
		"terminationGracePeriodSeconds": 1,
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"securityContext": map[string]any{
			"runAsNonRoot": true, "runAsUser": 10001, "runAsGroup": 10001, "fsGroup": 10001,
			"seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"containers": []any{map[string]any{
			"name":            "simulator",
			"image":           e.Image,
			"imagePullPolicy": "IfNotPresent",
			// Read the envelope once from stdin; stdin closes when the worker detaches.
			"stdin":     true,
			"stdinOnce": true,
			"env":       []any{map[string]any{"name": "TMPDIR", "value": "/work"}},
			"resources": map[string]any{"requests": requests, "limits": limits},
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "privileged": false,
				"capabilities": map[string]any{"drop": []any{"ALL"}},
			},
			"volumeMounts": []any{map[string]any{"name": "work", "mountPath": "/work"}},
		}},
		"volumes": []any{map[string]any{"name": "work", "emptyDir": map[string]any{
			"medium": "Memory", "sizeLimit": strconv.Itoa(e.WorkMB) + "Mi",
		}}},
	}
	if e.RuntimeClass != "" {
		spec["runtimeClassName"] = e.RuntimeClass
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":        podName(c),
			"labels":      map[string]any{"app": "lab-run", "qslate.lab/managed": "true"},
			"annotations": map[string]any{"qslate.lab/run": c.ID},
		},
		"spec": spec,
	}
}

func (k *Kubernetes) Run(ctx context.Context, c domain.Claim, progress func(int, json.RawMessage) error) (domain.Result, error) {
	if !domain.ValidID(c.ID) || !domain.ValidID(c.Token) || k.imageID == "" {
		return domain.Result{}, domain.ErrInvalid
	}
	input, e := envelope(k.Config, c)
	if e != nil {
		return domain.Result{}, e
	}
	manifest, e := json.Marshal(k.pod(c))
	if e != nil {
		return domain.Result{}, e
	}
	create := k.kubectl(ctx, "create", "--filename", "-", "--output", "name")
	create.Stdin = bytes.NewReader(manifest)
	if _, e = create.Output(); e != nil {
		return domain.Result{}, errors.New("simulator pod creation failed")
	}
	if e = ctx.Err(); e != nil {
		return domain.Result{}, e
	}
	// "kubectl attach --pod-running-timeout" can still try before the container exists
	// ("container not found"): wait until it has started. This also covers the image pull.
	timeout := strconv.Itoa(k.Config.Execution.TimeoutSeconds) + "s"
	if e = k.kubectl(ctx, "wait", "pod/"+podName(c), "--for", "jsonpath={.status.containerStatuses[0].started}=true", "--timeout", timeout).Run(); e != nil {
		return domain.Result{}, errors.New("simulator pod did not start")
	}
	// Like "docker start --attach --interactive": the simulator blocks on stdin until
	// the envelope arrives, so no output can be missed before the attach.
	cmd := k.kubectl(ctx, "attach", podName(c), "--container", "simulator", "--stdin", "--quiet", "--pod-running-timeout", timeout)
	cmd.Stdin = bytes.NewReader(input)
	stderr := &boundedBuffer{limit: 4096}
	cmd.Stderr = stderr
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		return domain.Result{}, e
	}
	if e = cmd.Start(); e != nil {
		return domain.Result{}, e
	}
	result, found, protocolErr := readProtocol(stdout, k.Config, progress)
	if protocolErr != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait() // kubectl attach does not report the container's exit code
	if ctx.Err() != nil {
		return domain.Result{}, ctx.Err()
	}
	if protocolErr != nil {
		return domain.Result{}, protocolErr
	}
	if !found || !k.succeeded(ctx, c) {
		return domain.Result{}, errors.New("simulator process did not return artifacts")
	}
	return finalize(k.Config, result)
}

// succeeded waits for the pod to stop and reports whether the simulator exited 0.
func (k *Kubernetes) succeeded(ctx context.Context, c domain.Claim) bool {
	for {
		b, e := k.kubectl(ctx, "get", "pod", podName(c), "--output", "jsonpath={.status.phase}").Output()
		switch phase := strings.TrimSpace(string(b)); {
		case e != nil || phase == "Failed":
			return false
		case phase == "Succeeded":
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Cleanup deletes exactly this claim's pod (by its derived name, never a selection)
// and waits until it is gone.
func (k *Kubernetes) Cleanup(ctx context.Context, c domain.Claim) error {
	if !domain.ValidID(c.ID) || !domain.ValidID(c.Token) {
		return domain.ErrInvalid
	}
	deadline := "8s"
	if d, ok := ctx.Deadline(); ok {
		deadline = strconv.Itoa(max(1, int(time.Until(d).Seconds()))) + "s"
	}
	return k.kubectl(ctx, "delete", "pod", podName(c), "--ignore-not-found", "--now", "--wait", "--timeout", deadline).Run()
}
