package execution

import (
	"qslate/services/lab/internal/domain"
	"qslate/services/lab/internal/service"
	"strings"
	"testing"
)

func TestExecutionArgumentsNeverMountDataOrExposeCredentials(t *testing.T) {
	c, e := service.LoadConfig("../../config/lab.json")
	if e != nil {
		t.Fatal(e)
	}
	d := Docker{Config: c, imageID: "sha256:" + strings.Repeat("a", 64)}
	args := d.args(domain.Claim{ID: domain.ID(), Token: domain.ID()})
	all := strings.Join(args, " ")
	for _, required := range []string{"--runtime runsc", "--network none", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges", "--memory-swap 512m", "--pids-limit 64", "--user 10001:10001", "--tmpfs /work:"} {
		if !strings.Contains(all, required) {
			t.Fatal("missing isolation:", required)
		}
	}
	for _, forbidden := range []string{"--volume", "--mount", "--env", "--privileged", "--pid host", "--network host", "docker.sock"} {
		if strings.Contains(all, forbidden) {
			t.Fatal("unsafe execution arguments")
		}
	}
}
func TestLogsAreBoundedValidUTF8AndRedacted(t *testing.T) {
	s := clean("token=abc Bearer xyz password=secret "+strings.Repeat("é", 100), 90)
	if strings.Contains(s, "abc") || strings.Contains(s, "xyz") || strings.Contains(s, "secret") || len(s) > 90 {
		t.Fatal(s)
	}
}

func TestLiveEquityPointIsOptionalAndSanitized(t *testing.T) {
	if raw, ok := (*livePoint)(nil).sanitize(); !ok || raw != nil {
		t.Fatal("progress without an equity point must stay valid")
	}
	v := 10012.5
	raw, ok := (&livePoint{Time: "2024-01-01T00:00:00+00:00", Equity: &v}).sanitize()
	if !ok || string(raw) != `{"equity":"10012.5","time":"2024-01-01T00:00:00+00:00"}` {
		t.Fatal(string(raw), ok)
	}
	if _, ok = (&livePoint{Time: "t"}).sanitize(); ok {
		t.Fatal("missing equity accepted")
	}
	if _, ok = (&livePoint{Time: strings.Repeat("x", 65), Equity: &v}).sanitize(); ok {
		t.Fatal("oversized time accepted")
	}
}
