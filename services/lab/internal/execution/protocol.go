package execution

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"qslate/services/lab/internal/domain"
	"qslate/services/lab/internal/service"
	"strconv"
)

// The simulator protocol, shared by every runner: the frozen run goes to the
// simulator's stdin as one JSON envelope; its stdout is NDJSON, "progress" lines
// then exactly one "result" line.

// envelope checks the frozen inputs against their pinned checksums and encodes them.
func envelope(cfg service.Config, c domain.Claim) ([]byte, error) {
	for _, pin := range []struct{ value, expected string }{{c.Frozen.Source, c.Frozen.SourceSHA256}, {c.Frozen.CSV, c.Frozen.DatasetSHA256}} {
		sum := sha256.Sum256([]byte(pin.value))
		if hex.EncodeToString(sum[:]) != pin.expected {
			return nil, errors.New("frozen input checksum mismatch")
		}
	}
	return json.Marshal(map[string]any{"job_id": c.ID, "input": c.Frozen.Input, "source": c.Frozen.Source, "csv": c.Frozen.CSV, "max_log_bytes": cfg.MaxLogBytes})
}

// readProtocol reads the simulator's stdout until EOF or the first protocol error.
// found reports whether a valid result line was read.
func readProtocol(stdout io.Reader, cfg service.Config, progress func(int, json.RawMessage) error) (result domain.Result, found bool, protocolErr error) {
	var e error
	// A bounded reader caps total protocol output, including deliberately noisy strategies.
	scanner := bufio.NewScanner(io.LimitReader(stdout, int64(cfg.MaxArtifactBytes)+65537))
	scanner.Buffer(make([]byte, 4096), cfg.MaxArtifactBytes+1)
	total := 0
	for scanner.Scan() {
		line := scanner.Bytes()
		total += len(line) + 1
		if total > cfg.MaxArtifactBytes+65536 {
			protocolErr = errors.New("artifact output limit exceeded")
			break
		}
		var event struct {
			Type     string        `json:"type"`
			Progress int           `json:"progress"`
			Equity   *livePoint    `json:"equity"`
			Result   domain.Result `json:"result"`
		}
		if e = json.Unmarshal(line, &event); e != nil {
			protocolErr = errors.New("invalid simulator protocol")
			break
		}
		switch event.Type {
		case "progress":
			if found || event.Progress < 0 || event.Progress > 99 {
				protocolErr = errors.New("invalid simulator progress")
			} else if point, ok := event.Equity.sanitize(); !ok {
				protocolErr = errors.New("invalid simulator equity point")
			} else {
				protocolErr = progress(event.Progress, point)
			}
		case "result":
			if found || len(line) > cfg.MaxArtifactBytes || (event.Result.Status != "completed" && event.Result.Status != "failed") {
				protocolErr = errors.New("invalid simulator result")
			} else {
				result = event.Result
				found = true
			}
		default:
			protocolErr = errors.New("unsupported simulator event")
		}
		if protocolErr != nil {
			break
		}
	}
	if e = scanner.Err(); e != nil && protocolErr == nil {
		protocolErr = e
	}
	return result, found, protocolErr
}

// finalize bounds and sanitizes the artifacts of a run that returned a result.
func finalize(cfg service.Config, result domain.Result) (domain.Result, error) {
	if len(result.Trades) > cfg.MaxDatasetRows*100 || len(result.Equity) > cfg.MaxDatasetRows || len(result.Telemetry) > cfg.MaxDatasetRows {
		return domain.Result{}, errors.New("artifact row limit exceeded")
	}
	result.Logs = clean(result.Logs, cfg.MaxLogBytes)
	result.Error = clean(result.Error, 512)
	if len(result.Summary) == 0 || !json.Valid(result.Summary) {
		return domain.Result{}, errors.New("missing simulator summary")
	}
	return result, nil
}

// livePoint is the equity snapshot the simulator attaches to progress events.
type livePoint struct {
	Time   string   `json:"time"`
	Equity *float64 `json:"equity"`
}

// sanitize re-encodes the point with only the known fields, in the same shape as
// the equity-curve endpoint (decimal-string equity). A missing point is valid.
func (p *livePoint) sanitize() (json.RawMessage, bool) {
	if p == nil {
		return nil, true
	}
	if p.Equity == nil || len(p.Time) > 64 || math.IsNaN(*p.Equity) || math.IsInf(*p.Equity, 0) {
		return nil, false
	}
	raw, e := json.Marshal(map[string]string{"time": p.Time, "equity": strconv.FormatFloat(*p.Equity, 'f', -1, 64)})
	return raw, e == nil
}
