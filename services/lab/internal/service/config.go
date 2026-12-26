package service

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const EngineRevision = "fb63ed3180ac263019c1b6524da90826f6b316a2"

type Dataset struct {
	ID        string `json:"id"`
	VersionID string `json:"version_id"`
	File      string `json:"file"`
	SHA256    string `json:"sha256"`
	OwnerID   int64  `json:"owner_id,omitempty"`
}
type ExecutionConfig struct {
	Enabled        bool   `json:"enabled"`
	Mode           string `json:"mode"`
	Image          string `json:"image"`
	Runtime        string `json:"runtime"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MemoryMB       int    `json:"memory_mb"`
	CPUs           int    `json:"cpus"`
	PIDs           int    `json:"pids"`
	WorkMB         int    `json:"work_mb"`
	// Backend is "docker" (default, the docker CLI on the worker's host) or
	// "kubernetes" (one pod per run in Namespace, through kubectl). omitempty keeps
	// the execution hash of existing Docker configurations unchanged.
	Backend      string `json:"backend,omitempty"`
	Namespace    string `json:"namespace,omitempty"`
	RuntimeClass string `json:"runtime_class,omitempty"`
}

var (
	dnsLabel    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	pinnedImage = regexp.MustCompile(`^[a-z0-9][a-z0-9./_:-]{0,200}@sha256:[a-f0-9]{64}$`)
)

// validBackend: Kubernetes needs a namespace, and in isolated mode a digest-pinned
// image and the RuntimeClass that maps to runsc (gVisor).
func (e ExecutionConfig) validBackend() bool {
	switch e.Backend {
	case "", "docker":
		return e.Namespace == "" && e.RuntimeClass == ""
	case "kubernetes":
		if !dnsLabel.MatchString(e.Namespace) {
			return false
		}
		if e.Mode == "isolated" {
			return pinnedImage.MatchString(e.Image) && dnsLabel.MatchString(e.RuntimeClass)
		}
		return e.RuntimeClass == ""
	}
	return false
}

type Config struct {
	MaxDatasetBytes     int64           `json:"max_dataset_bytes"`
	MaxDatasetRows      int             `json:"max_dataset_rows"`
	MaxArtifactBytes    int             `json:"max_artifact_bytes"`
	MaxLogBytes         int             `json:"max_log_bytes"`
	MaxOptimizationRuns int             `json:"max_optimization_runs"`
	MaxOutstandingRuns  int             `json:"max_outstanding_runs"`
	MaxPageSize         int             `json:"max_page_size"`
	DataRoot            string          `json:"data_root"`
	Datasets            []Dataset       `json:"datasets"`
	AllowedOrigins      []string        `json:"allowed_origins"`
	Execution           ExecutionConfig `json:"execution"`
}

func LoadConfig(path string) (Config, error) {
	var c Config
	f, e := os.Open(path)
	if e != nil {
		return c, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if e != nil {
		return c, e
	}
	if len(b) > 1<<20 {
		return c, errors.New("Lab configuration too large")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(&c); e != nil {
		return c, e
	}
	if d.Decode(new(any)) != io.EOF {
		return c, errors.New("expected one configuration object")
	}
	if e = c.Validate(); e != nil {
		return c, e
	}
	if c.Execution.Mode == "local-development" && os.Getenv("LAB_ALLOW_LOCAL_EXECUTION") != "true" {
		return c, errors.New("local Lab execution requires LAB_ALLOW_LOCAL_EXECUTION=true")
	}
	return c, nil
}
func (c Config) Validate() error {
	e := c.Execution
	validRuntime := (e.Mode == "isolated" && e.Runtime == "runsc") || (e.Mode == "local-development" && e.Runtime == "runc")
	if c.MaxDatasetBytes < 1 || c.MaxDatasetBytes > 16<<20 || c.MaxDatasetRows < 2 || c.MaxDatasetRows > 100000 || c.MaxArtifactBytes < 1024 || c.MaxArtifactBytes > 32<<20 || c.MaxLogBytes < 1 || c.MaxLogBytes > 65536 || c.MaxOptimizationRuns < 1 || c.MaxOptimizationRuns > 100 || c.MaxOutstandingRuns < c.MaxOptimizationRuns || c.MaxOutstandingRuns > 1000 || c.MaxPageSize < 1 || c.MaxPageSize > 1000 || c.DataRoot == "" || e.TimeoutSeconds < 1 || e.TimeoutSeconds > 600 || e.MemoryMB < 128 || e.MemoryMB > 4096 || e.CPUs < 1 || e.CPUs > 8 || e.PIDs < 16 || e.PIDs > 256 || e.WorkMB < 16 || e.WorkMB > 256 || !validRuntime || !e.validBackend() || !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9/_.:@-]{0,255}$`).MatchString(e.Image) {
		return errors.New("invalid Lab limits or execution mode")
	}
	seen := map[string]bool{}
	for _, d := range c.Datasets {
		sum, err := hex.DecodeString(d.SHA256)
		key := d.ID + "/" + d.VersionID
		if d.ID == "" || len(d.ID) > 128 || d.VersionID == "" || len(d.VersionID) > 128 || d.OwnerID < 0 || !filepath.IsLocal(d.File) || strings.Contains(d.File, "\\") || err != nil || len(sum) != 32 || seen[key] {
			return errors.New("invalid or duplicate versioned dataset")
		}
		seen[key] = true
	}
	return nil
}
