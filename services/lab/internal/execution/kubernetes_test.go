package execution

import (
	"encoding/json"
	"qslate/services/lab/internal/domain"
	"qslate/services/lab/internal/service"
	"regexp"
	"strings"
	"testing"
)

func kubernetesConfig(t *testing.T) service.Config {
	c, e := service.LoadConfig("../../config/lab.json")
	if e != nil {
		t.Fatal(e)
	}
	c.Execution.Backend = "kubernetes"
	c.Execution.Namespace = "qslate-staging-runs"
	c.Execution.RuntimeClass = "gvisor"
	c.Execution.Image = "ghcr.io/qslate/simulator@sha256:" + strings.Repeat("a", 64)
	if e = c.Validate(); e != nil {
		t.Fatal(e)
	}
	return c
}

func TestPodNameIsAValidDeterministicDNSLabel(t *testing.T) {
	c := domain.Claim{ID: domain.ID(), Token: domain.ID()}
	name := podName(c)
	if !regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`).MatchString(name) || name != podName(c) {
		t.Fatal("invalid or unstable pod name:", name)
	}
	if podName(domain.Claim{ID: c.ID, Token: domain.ID()}) == name {
		t.Fatal("a new claim of the same run must get another pod")
	}
}

func TestPodIsIsolatedAndBounded(t *testing.T) {
	k := Kubernetes{Config: kubernetesConfig(t)}
	raw, _ := json.Marshal(k.pod(domain.Claim{ID: domain.ID(), Token: domain.ID()}))
	all := string(raw)
	for _, required := range []string{
		`"runtimeClassName":"gvisor"`, `"automountServiceAccountToken":false`, `"enableServiceLinks":false`,
		`"restartPolicy":"Never"`, `"activeDeadlineSeconds":150`, `"runAsNonRoot":true`, `"runAsUser":10001`,
		`"type":"RuntimeDefault"`, `"allowPrivilegeEscalation":false`, `"readOnlyRootFilesystem":true`,
		`"drop":["ALL"]`, `"memory":"512Mi"`, `"limits":{"cpu":"1"`, `"requests":{"cpu":"100m"`, `"medium":"Memory"`, `"sizeLimit":"64Mi"`,
		`"stdin":true`, `"stdinOnce":true`, `"app":"lab-run"`,
	} {
		if !strings.Contains(all, required) {
			t.Fatal("missing isolation:", required)
		}
	}
	for _, forbidden := range []string{"hostPath", "hostNetwork", "hostPID", "serviceAccountName", "secret", "envFrom", "DATABASE_URL", `"privileged":true`} {
		if strings.Contains(all, forbidden) {
			t.Fatal("unsafe pod spec:", forbidden)
		}
	}
}

func TestKubernetesConfigurationRequiresPinnedImageNamespaceAndRuntimeClass(t *testing.T) {
	for name, mutate := range map[string]func(*service.ExecutionConfig){
		"tag instead of digest": func(e *service.ExecutionConfig) { e.Image = "ghcr.io/qslate/simulator:latest" },
		"no namespace":          func(e *service.ExecutionConfig) { e.Namespace = "" },
		"invalid namespace":     func(e *service.ExecutionConfig) { e.Namespace = "Runs_NS" },
		"no runtime class":      func(e *service.ExecutionConfig) { e.RuntimeClass = "" },
		"unknown backend":       func(e *service.ExecutionConfig) { e.Backend = "nomad" },
	} {
		c := kubernetesConfig(t)
		mutate(&c.Execution)
		if c.Validate() == nil {
			t.Fatal("accepted:", name)
		}
	}
	docker, _ := service.LoadConfig("../../config/lab.json")
	docker.Execution.Namespace = "qslate-staging-runs"
	if docker.Validate() == nil {
		t.Fatal("namespace accepted for the Docker backend")
	}
}

func TestDockerExecutionHashIsUnchangedByTheNewFields(t *testing.T) {
	c, _ := service.LoadConfig("../../config/lab.json")
	raw, _ := json.Marshal(c.Execution)
	for _, field := range []string{"backend", "namespace", "runtime_class"} {
		if strings.Contains(string(raw), field) {
			t.Fatal("queued Docker runs would no longer match their execution hash:", field)
		}
	}
}
