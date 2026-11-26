package main

import (
	"slices"
	"strings"
	"testing"
)

const familyPinMsg = "계열 교체는 소유자 명시 승인 없이 금지"

func TestKeyFamiliesStayPinned(t *testing.T) {
	pinned := map[string][3]string{
		"codex-low-h":     {"Luna", "luna", "gpt-"},
		"codex-medium-m":  {"Terra", "terra", "gpt-"},
		"codex-high-l":    {"Sol", "sol", "gpt-"},
		"codex-high-m":    {"Sol", "sol", "gpt-"},
		"codex-top-h":     {"Astra", "astra", "gpt-"},
		"codex-top-m":     {"Astra", "astra", "gpt-"},
		"claude-low-h":    {"Haiku", "haiku", "haiku-"},
		"claude-low-m":    {"Haiku", "haiku", "haiku-"},
		"claude-high-l":   {"Opus", "opus", "opus-"},
		"claude-high-m":   {"Opus", "opus", "opus-"},
		"claude-medium-m": {"Sonnet", "sonnet", "sonnet-"},
		"claude-top-h":    {"Fable", "fable", "fable-"},
		"claude-top-m":    {"Fable", "fable", "fable-"},
		"gemini-medium-m": {"Gemini", "gemini-flash", "gemini-"},
	}
	var m modelManifest
	if err := decodeModels(embeddedModels, &m); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, k := range m.Keys {
		want, ok := pinned[k.Key]
		if !ok {
			t.Errorf("%s: 고정 표에 없는 키. %s", k.Key, familyPinMsg)
			continue
		}
		seen[k.Key] = true
		if k.Tier != want[0] {
			t.Errorf("%s: tier %q, 고정값 %q. %s", k.Key, k.Tier, want[0], familyPinMsg)
		}
		if k.Model != want[1] {
			t.Errorf("%s: 별칭 %q, 고정값 %q. %s", k.Key, k.Model, want[1], familyPinMsg)
		}
		id := m.Models[k.Model]
		if !strings.HasPrefix(id, want[2]) {
			t.Errorf("%s: 모델 ID %q 는 접두사 %q 가 아니다. %s", k.Key, id, want[2], familyPinMsg)
		}
		if k.Family == familyOpenAI {
			if parts, ok := parseModelID(id); !ok || parts.word != want[1] || parts.suffix != "" {
				t.Errorf("%s: 모델 ID %q 의 계열은 %s 여야 한다. %s", k.Key, id, want[1], familyPinMsg)
			}
		}
	}
	for key := range pinned {
		if !seen[key] {
			t.Errorf("%s: models.yaml 에 없다. %s", key, familyPinMsg)
		}
	}
}

func TestNewestModelIDIgnoresOtherFamilies(t *testing.T) {
	list := []string{"gpt-9.0-astra", "gpt-9.0-terra", "gpt-6.3-sol", "gpt-9.0-sol-high", "fable-9.9-medium", "haiku-9.9-medium", "gemini-9-pro-medium"}
	for _, c := range []struct{ cur, want string }{
		{"gpt-6.2-sol", "gpt-6.3-sol"},
		{"gpt-6.1-terra", "gpt-9.0-terra"},
		{"gpt-6.2-astra", "gpt-9.0-astra"},
		{"fable-5.2-medium", ""},
		{"haiku-5.5-medium", ""},
		{"gemini-3.8-flash-medium", ""},
	} {
		if got := newestModelID(c.cur, list); got != c.want {
			t.Errorf("newestModelID(%s) = %q, want %q (다른 계열 slug 는 버전이 높아도 고르지 않는다)", c.cur, got, c.want)
		}
	}
}

// Owner preference: planned implementation defaults to Opus low with Sol low as
// the alternate, and the critical lane still follows the actual author family.
func TestPlannedProducePrefersOpusLow(t *testing.T) {
	for _, name := range []string{"feature", "bugfix", "refactor"} {
		p, err := loadPlaybook("playbooks/" + name + ".yaml")
		if err != nil {
			t.Fatal(err)
		}
		prod := p.Stages["produce"]
		if prod.Model != "claude-high-l" || prod.Purpose != "mech-impl" || !strings.Contains(prod.Notes, "codex-high-l") {
			t.Errorf("%s produce = %q/%q", name, prod.Model, prod.Purpose)
		}
		if lane := p.Stages["verify"].Lanes["critical"]; lane.Model != "other_family(author)" {
			t.Errorf("%s critical lane = %q", name, lane.Model)
		}
	}
	for key, effort := range map[string]string{"claude-high-l": "low", "codex-high-l": "low"} {
		m, err := modelByKey(key)
		if err != nil || m.Effort != effort {
			t.Errorf("%s effort = %q %v", key, m.Effort, err)
		}
	}
	// Bilateral swap: the default falls back to the alternate at the same low effort.
	if m, ok := nextFallback("mech-impl", "claude-high-l", roleProduce, nil, nil, nil); !ok || m.Key != "codex-high-l" {
		t.Errorf("opus low fallback = %s %v", m.Key, ok)
	}
}

// A stale --reviews reference to a replaced producer still sees the replacement's
// family, so a Codex reviewer cannot verify work a Codex replacement finished.
func TestFamiliesOfFollowsReplacementLineage(t *testing.T) {
	r := &Run{Workers: []*Worker{
		{Name: "p", Family: familyAnthropic, Status: "capacity"},
		{Name: "p-f1", Family: familyOpenAI, FallbackOf: "p"},
	}}
	got, err := familiesOf(r, []string{"p"})
	if err != nil || !slices.Contains(got, familyAnthropic) || !slices.Contains(got, familyOpenAI) {
		t.Fatalf("stale ref families = %v %v", got, err)
	}
	if got, _ := familiesOf(r, []string{"p-f1"}); !slices.Equal(got, []string{familyOpenAI}) {
		t.Fatalf("current ref families = %v", got)
	}
	m, _ := modelByKey("codex-high-l")
	if _, err := checkLane(roleCritical, m, []string{familyAnthropic, familyOpenAI}, nil); err == nil {
		t.Fatal("codex critic accepted for codex-finished work")
	}
}

func TestInlineCriticFamilyUsesActualKey(t *testing.T) {
	taskEnv(t)
	task, err := newTask("ask", "codex-high-l", "review", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveTask(task); err != nil {
		t.Fatal(err)
	}
	if fam := inlineCriticFamily(task.Run, "claude-medium-m", task.ID); fam != familyOpenAI {
		t.Fatalf("actual family = %s", fam)
	}
	if fam := inlineCriticFamily(task.Run, "claude-medium-m", ""); fam != familyAnthropic {
		t.Fatalf("declared family = %s", fam)
	}
}
