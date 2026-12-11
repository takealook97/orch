package main

import (
	"strings"
	"testing"
)

func TestContractTemplateStopCause(t *testing.T) {
	t.Setenv("ORCH_HOME", t.TempDir())
	r := &Run{ID: "stop-cause"}
	for _, role := range []string{roleProduce, "verify-critical"} {
		body := contractTemplate(r, "impl", role, "claude-high-l")
		if strings.Contains(body, "stop_cause") || strings.Contains(body, "## Preflight") {
			t.Fatalf("%s template changed:\n%s", role, body)
		}
	}
	base := contractTemplate(r, "zzname", roleProduce, "claude-high-l")
	for _, tc := range []struct{ name, role string }{{"zzname", "integrate"}, {"deploy-web", roleProduce}} {
		body := contractTemplate(r, tc.name, tc.role, "claude-high-l")
		if !strings.Contains(body, "- status: done | blocked | partial"+contractStopCause+"\n") || !strings.Contains(body, contractPreflight) {
			t.Fatalf("%s/%s lacks stop_cause or preflight:\n%s", tc.name, tc.role, body)
		}
		for _, item := range []string{"Dependencies installed", "Pre-push CI time limit", "Free disk vs expected writes", "Commit author condition", "Explicit push/deploy authority"} {
			if !strings.Contains(body, item) {
				t.Errorf("preflight lacks %q", item)
			}
		}
		// Apart from the two additions, the template is the produce template byte for byte.
		stripped := strings.Replace(strings.Replace(body, contractStopCause, "", 1), contractPreflight, "", 1)
		want := strings.ReplaceAll(base, "zzname", tc.name)
		want = strings.Replace(want, "stage: "+roleProduce, "stage: "+tc.role, 1)
		if stripped != want {
			t.Fatalf("%s/%s differs beyond the additions:\n%s", tc.name, tc.role, stripped)
		}
	}
}
