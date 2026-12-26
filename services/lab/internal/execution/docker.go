// Package execution runs the imported simulator outside the Go API process.
package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"qslate/services/lab/internal/domain"
	"qslate/services/lab/internal/service"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Docker struct {
	Config  service.Config
	imageID string
}

func (d *Docker) Preflight(ctx context.Context) error {
	if !d.Config.Execution.Enabled {
		return domain.ErrUnavailable
	}
	runtimeTemplate := fmt.Sprintf(`{{json .Runtimes.%s}}`, d.Config.Execution.Runtime)
	b, e := exec.CommandContext(ctx, "docker", "info", "--format", runtimeTemplate).Output()
	if e != nil || string(bytes.TrimSpace(b)) == "null" || len(bytes.TrimSpace(b)) == 0 {
		return fmt.Errorf("%s runtime unavailable", d.Config.Execution.Runtime)
	}
	b, e = exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", d.Config.Execution.Image).Output()
	if e != nil {
		return errors.New("simulator image unavailable; build or provision the configured image")
	}
	id := strings.TrimSpace(string(b))
	if !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(id) {
		return errors.New("invalid image identity")
	}
	d.imageID = id
	return nil
}
func (d *Docker) ImageID() string         { return d.imageID }
func containerName(c domain.Claim) string { return "qslate-lab-" + c.ID + "-" + c.Token }
func (d *Docker) args(c domain.Claim) []string {
	e := d.Config.Execution
	return []string{"create", "--name", containerName(c), "--label", "qslate.lab.managed=true", "--label", "qslate.lab.claim=" + c.Token, "--label", "qslate.lab.run=" + c.ID, "--runtime", e.Runtime, "--network", "none", "--read-only", "--user", "10001:10001", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--memory", strconv.Itoa(e.MemoryMB) + "m", "--memory-swap", strconv.Itoa(e.MemoryMB) + "m", "--cpus", strconv.Itoa(e.CPUs), "--pids-limit", strconv.Itoa(e.PIDs), "--ulimit", "nofile=64:64", "--ulimit", "core=0:0", "--tmpfs", fmt.Sprintf("/work:rw,noexec,nosuid,nodev,size=%dm,uid=10001,gid=10001,mode=0700", e.WorkMB), "--stop-timeout", "1", "--log-driver", "none", "-i", d.imageID}
}

// Cleanup resolves only this exact claim's labelled container, never a broad prune.
func (d *Docker) Cleanup(ctx context.Context, c domain.Claim) error {
	if !domain.ValidID(c.ID) || !domain.ValidID(c.Token) {
		return domain.ErrInvalid
	}
	b, e := exec.CommandContext(ctx, "docker", "ps", "-aq", "--no-trunc", "--filter", "name=^/"+regexp.QuoteMeta(containerName(c))+"$", "--filter", "label=qslate.lab.managed=true", "--filter", "label=qslate.lab.claim="+c.Token, "--filter", "label=qslate.lab.run="+c.ID).Output()
	if e != nil {
		return e
	}
	for _, id := range strings.Fields(string(b)) {
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(id) {
			return errors.New("invalid container identity")
		}
		if e = exec.CommandContext(ctx, "docker", "rm", "-f", id).Run(); e != nil {
			return e
		}
	}
	return nil
}

type boundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.Len()
	if remaining > len(p) {
		remaining = len(p)
	}
	if remaining > 0 {
		_, _ = b.Buffer.Write(p[:remaining])
	}
	return n, nil
}

var sensitive = regexp.MustCompile(`(?i)(bearer\s+[a-z0-9._~+/-]+|(?:password|secret|token|api[_-]?key)\s*[=:]\s*[^\s,;]+)`)

func clean(s string, max int) string {
	s = sensitive.ReplaceAllString(s, "[REDACTED]")
	s = strings.ToValidUTF8(s, "�")
	if len(s) > max {
		s = s[:max]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

// progress receives the percentage and, when the simulator sent one, a sanitized
// live equity point {"time","equity"} (nil otherwise).
func (d *Docker) Run(ctx context.Context, c domain.Claim, progress func(int, json.RawMessage) error) (domain.Result, error) {
	if !domain.ValidID(c.ID) || !domain.ValidID(c.Token) || d.imageID == "" {
		return domain.Result{}, domain.ErrInvalid
	}
	input, e := envelope(d.Config, c)
	if e != nil {
		return domain.Result{}, e
	}
	// Create first: cancellation during creation cannot leave a late-started orphan job.
	if _, e = exec.CommandContext(ctx, "docker", d.args(c)...).Output(); e != nil {
		return domain.Result{}, e
	}
	if e = ctx.Err(); e != nil {
		return domain.Result{}, e
	}
	cmd := exec.CommandContext(ctx, "docker", "start", "--attach", "--interactive", containerName(c))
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
	result, found, protocolErr := readProtocol(stdout, d.Config, progress)
	if protocolErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return domain.Result{}, ctx.Err()
	}
	if protocolErr != nil {
		return domain.Result{}, protocolErr
	}
	if waitErr != nil || !found {
		return domain.Result{}, errors.New("simulator process did not return artifacts")
	}
	return finalize(d.Config, result)
}
