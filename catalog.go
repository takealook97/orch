package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Model is one fixed model × effort entry. Heads choose by Key only; orch assembles the CLI arguments.
// Keys are <CLI>-<tier>-<effort initial>, where the tier is the model's rank in its vendor lineup,
// so a key survives a model rename. The embedded manifest supplies defaults; a local overlay
// can update shared model ids and per-key effort, and per-key env vars override the model id.
type Model struct {
	Name    string
	Tier    string
	Key     string
	Kind    string // herdr agent kind
	Family  string
	Cost    string
	Summary string
	Default string // model id used when modelVar(m) is unset
	Effort  string // key effort when explicit; legacy Claude and Gemini defaults encode effort in the model name
	// An invocation pins its selection before slow account or pane setup begins.
	resolvedID     string
	resolvedSource string
	// Older Claude keys let the model name supply effort before a key overlay.
	claudeEffortFromName bool
}

const (
	familyOpenAI    = "openai"
	familyAnthropic = "anthropic"
	familyGoogle    = "google"
)

var embeddedManifest = mustManifest()
var catalog, _ = embeddedManifest.catalog()

// modelVar is the environment variable that overrides m's model id: the key upper-cased with
// underscores (codex-high-m -> CODEX_HIGH_M).
func modelVar(m Model) string { return strings.ToUpper(strings.ReplaceAll(m.Key, "-", "_")) }

// modelID returns the model id for m, preferring its environment variable over the default.
func modelID(m Model) (string, error) { id, _, err := resolvedModel(m); return id, err }

// canonicalModelKey preserves saved runs and requests using the former Luna key.
func canonicalModelKey(key string) string {
	if k, ok := embeddedManifest.Aliases[key]; ok {
		return k
	}
	return key
}

func modelByKey(key string) (Model, error) {
	key = canonicalModelKey(key)
	for _, m := range catalog {
		if m.Key == key {
			resolved, _, _, err := resolveModel(m)
			return resolved, err
		}
	}
	keys := make([]string, 0, len(catalog))
	for _, m := range catalog {
		keys = append(keys, m.Key)
	}
	return Model{}, fmt.Errorf("model key not in catalog %q (allowed: %s)", key, strings.Join(keys, ", "))
}

// launchArgs returns the native CLI arguments for a worker, including the bypass flag.
func launchArgs(m Model, noDaemon bool) ([]string, error) {
	a, err := adapterFor(m.Kind)
	if err != nil {
		return nil, err
	}
	return a.interactive(m, noDaemon)
}

// Roles (contract stages). Verification roles carry family constraints.
const (
	roleRecon       = "recon"
	roleDesign      = "design"
	roleProduce     = "produce"
	roleIntegrate   = "integrate"
	roleMech        = "verify-mech"
	roleCritical    = "verify-critical"
	roleNeutral     = "verify-neutral"
	roleAdversarial = "verify-adversarial"
)

var roles = []string{roleRecon, roleDesign, roleProduce, roleIntegrate, roleMech, roleCritical, roleNeutral, roleAdversarial}

func isVerifyRole(role string) bool { return strings.HasPrefix(role, "verify-") }

// Fallback chains by purpose (design §9.4). The first entry is the primary key.
var chains = embeddedManifest.Fallbacks

func purposeNames() []string {
	out := make([]string, 0, len(chains))
	for k := range chains {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// checkLane enforces design §9.3. authors are the families of the reviewed workers;
// critics are the families of existing critical reviewers of the same targets.
// It returns an error for a hard violation and warnings for soft ones.
func checkLane(role string, m Model, authors, critics []string) (warnings []string, err error) {
	if !isVerifyRole(role) {
		return nil, nil
	}
	if role != roleMech && len(authors) == 0 {
		return nil, fmt.Errorf("%s lane requires --reviews (worker under review) or --author-family (author outside the run, such as Head)", role)
	}
	switch role {
	case roleCritical:
		if slices.Contains(authors, m.Family) {
			return nil, fmt.Errorf("critical lane must use a different family from the author: %s(%s) matches the author family", m.Key, m.Family)
		}
	case roleNeutral:
		if slices.Contains(authors, m.Family) {
			return nil, fmt.Errorf("neutral lane must use a different family from the author: %s(%s)", m.Key, m.Family)
		}
		if m.Key != embeddedManifest.Rules.NeutralKey {
			warnings = append(warnings, fmt.Sprintf("%s takes the neutral lane instead of %s. Mark it as '%s substitute' in the final report", m.Key, embeddedManifest.Rules.NeutralKey, embeddedManifest.Rules.NeutralKey))
		}
	case roleAdversarial:
		if slices.Contains(embeddedManifest.Rules.AdversarialExclude, m.Key) {
			return nil, fmt.Errorf("do not use %s for an adversarial lane", m.Key)
		}
		if slices.Contains(authors, m.Family) {
			return nil, fmt.Errorf("adversarial lane must use a different family from the author: %s(%s)", m.Key, m.Family)
		}
		if slices.Contains(critics, m.Family) {
			warnings = append(warnings, "adversarial lane shares the critical reviewer family (recommended separation waived; sessions remain separate)")
		}
	}
	return warnings, nil
}

// nextFallback returns the next key in the purpose chain after current that passes lane checks.
func nextFallback(purpose, current, role string, authors, critics []string, tried []string) (Model, bool) {
	return selectFallback(purpose, current, role, authors, critics, tried, false)
}

// selectFallback keeps ordinary fallback forward-only. A confirmed capacity stop
// prefers a purpose-eligible peer, then allows an earlier key from another family.
func selectFallback(purpose, current, role string, authors, critics, tried []string, capacity bool) (Model, bool) {
	chain := chains[purpose]
	current = canonicalModelKey(current)
	if frontierKey(current) {
		return Model{}, false
	}
	start := slices.Index(chain, current) + 1
	var from Model
	if capacity {
		var err error
		from, err = modelByKey(current)
		if err != nil {
			return Model{}, false
		}
	}
	// Saved Haiku medium contracts occupy the same position as Haiku high.
	if start == 0 && current == "claude-low-m" {
		start = slices.Index(chain, "claude-low-h") + 1
	}
	// Normalize into fresh storage: callers may retain saved legacy keys.
	triedCanonical := []string{current}
	triedModels := map[string]bool{}
	for _, key := range tried {
		triedCanonical = append(triedCanonical, canonicalModelKey(key))
	}
	if capacity {
		for _, key := range triedCanonical {
			if m, err := modelByKey(key); err == nil {
				if identity, err := fallbackModelIdentity(m); err == nil {
					triedModels[identity] = true
				}
			}
		}
	}
	var forward, earlier Model
	for i, key := range chain {
		if (!capacity && i < start) || frontierKey(key) || slices.Contains(triedCanonical, key) ||
			slices.Contains(embeddedManifest.Rules.FallbackSkip[current], key) {
			continue
		}
		m, err := modelByKey(key)
		if err != nil {
			continue
		}
		if capacity {
			identity, err := fallbackModelIdentity(m)
			if err != nil || triedModels[identity] {
				continue
			}
		}
		if _, err := checkLane(role, m, authors, critics); err != nil {
			continue
		}
		if !capacity || m.Family != from.Family && peerTier(m.Tier) == from.Tier {
			return m, true
		}
		if i >= start && forward.Key == "" {
			forward = m
		} else if i < start && m.Family != from.Family && earlier.Key == "" {
			earlier = m
		}
	}
	if forward.Key != "" {
		return forward, true
	}
	return earlier, earlier.Key != ""
}

func frontierKey(key string) bool {
	return strings.HasSuffix(key, "-top-h") || strings.HasSuffix(key, "-top-m")
}

// Frontier keys are reasoning-only: these roles and purposes are refused for them.
var (
	frontierRefusedRoles    = []string{roleProduce, roleIntegrate}
	frontierRefusedPurposes = []string{"mech-impl", "impl", "hard-impl", "integrate"}
)

// checkFrontierUse refuses a frontier key for implementation or integration work.
// Empty role or purpose values are not matched.
func checkFrontierUse(key, role, purpose string) error {
	key = canonicalModelKey(key)
	if !frontierKey(key) {
		return nil
	}
	var what string
	switch {
	case role != "" && slices.Contains(frontierRefusedRoles, role):
		what = fmt.Sprintf("role %q", role)
	case purpose != "" && slices.Contains(frontierRefusedPurposes, purpose):
		what = fmt.Sprintf("purpose %q", purpose)
	default:
		return nil
	}
	return fmt.Errorf("frontier key %s is reasoning-only (design, analysis, review): refused for %s; use %s", key, what, frontierSuggestion(purpose))
}

// frontierDoError refuses orch do, which is always write execution, for a frontier key.
func frontierDoError(key string) error {
	return fmt.Errorf("frontier key %s is reasoning-only (design, analysis, review): refused for orch do; use claude-high-m (unresolved reasoning) or claude-high-l (complete plan); orch do is write execution, so use orch ask or a design or review pane for frontier reasoning", canonicalModelKey(key))
}

func mediumReasonKey(key string) bool {
	key = canonicalModelKey(key)
	return key == "codex-high-m" || key == "claude-high-m"
}

const mediumReasonAdvice = "name the reasoning the plan cannot settle, or write the plan and use claude-high-l or codex-high-l (choose by contract fit)"

func checkMediumReason(key, role, reason string) error {
	if mediumReasonKey(key) && (role == roleProduce || role == roleIntegrate || role == roleCritical) && strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%s needs --reason for role %q: %s", canonicalModelKey(key), role, mediumReasonAdvice)
	}
	return nil
}

func mediumDoError(key string) error {
	return fmt.Errorf("%s needs --reason for orch do: %s", canonicalModelKey(key), mediumReasonAdvice)
}

func frontierSuggestion(purpose string) string {
	for _, k := range chains[purpose] {
		if !frontierKey(canonicalModelKey(k)) {
			return k
		}
	}
	return "claude-high-m (unresolved reasoning) or claude-high-l (complete plan)"
}

func fallbackModelIdentity(m Model) (string, error) {
	id, err := modelID(m)
	if m.Kind == "claude" {
		id, _ = claudeModelArgs(id)
	}
	return m.Kind + " " + id, err
}

func peerTier(tier string) string {
	switch tier {
	case "Luna":
		return "Haiku"
	case "Haiku":
		return "Luna"
	case "Terra":
		return "Sonnet"
	case "Sonnet":
		return "Terra"
	case "Sol":
		return "Opus"
	case "Opus":
		return "Sol"
	}
	return ""
}

// withoutKind adds every chain key of the given CLI kind to tried, so a fallback must
// change CLI when all accounts of one kind are spent.
func withoutKind(purpose, kind string, tried []string) []string {
	out := slices.Clone(tried)
	for _, key := range chains[purpose] {
		if m, err := modelByKey(key); err == nil && m.Kind == kind && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

//go:embed models.yaml
var embeddedModels []byte

type manifestKey struct {
	Key    string `yaml:"key"`
	Kind   string `yaml:"kind"`
	Family string `yaml:"family"`
	Tier   string `yaml:"tier"`
	Model  string `yaml:"model"`
	Effort string `yaml:"effort"`
	Cost   string `yaml:"cost"`
	Use    string `yaml:"use"`
}
type manifestRules struct {
	LegacyModelEnv     map[string]string   `yaml:"legacy_model_env"`
	FallbackSkip       map[string][]string `yaml:"fallback_skip"`
	NeutralKey         string              `yaml:"neutral_key"`
	AdversarialExclude []string            `yaml:"adversarial_exclude"`
}
type modelManifest struct {
	Version   int                 `yaml:"version"`
	Models    map[string]string   `yaml:"models"`
	Keys      []manifestKey       `yaml:"keys"`
	Aliases   map[string]string   `yaml:"aliases"`
	Fallbacks map[string][]string `yaml:"fallbacks"`
	Rules     manifestRules       `yaml:"rules"`
}

func decodeModels(data []byte, out any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err != nil {
			return err
		}
		return fmt.Errorf("models manifest must contain one YAML document")
	}
	return nil
}
func validModelID(id string) bool {
	return id != "" && id == strings.TrimSpace(id) && !strings.HasPrefix(id, "-") && !strings.ContainsAny(id, " \t\r\n\"'")
}
func validEffort(e string) bool {
	return slices.Contains([]string{"", "low", "medium", "high", "xhigh"}, e)
}
func loadManifest(data []byte) (*modelManifest, error) {
	var mf modelManifest
	if err := decodeModels(data, &mf); err != nil {
		return nil, fmt.Errorf("model manifest: %w", err)
	}
	if mf.Version != 1 {
		return nil, fmt.Errorf("unsupported model manifest version %d", mf.Version)
	}
	if len(mf.Models) == 0 || len(mf.Keys) == 0 {
		return nil, fmt.Errorf("model manifest needs models and keys")
	}
	for name, id := range mf.Models {
		if !validModelID(id) {
			return nil, fmt.Errorf("invalid model id for %s: %q", name, id)
		}
	}
	keys := map[string]bool{}
	for _, k := range mf.Keys {
		if k.Key == "" || keys[k.Key] {
			return nil, fmt.Errorf("empty or duplicate model key %q", k.Key)
		}
		keys[k.Key] = true
		if _, ok := mf.Models[k.Model]; !ok {
			return nil, fmt.Errorf("%s: unknown model name %q", k.Key, k.Model)
		}
		if _, err := adapterFor(k.Kind); err != nil {
			return nil, err
		}
		if k.Family != map[string]string{"codex": familyOpenAI, "claude": familyAnthropic, "agy": familyGoogle}[k.Kind] || k.Tier == "" || !validEffort(k.Effort) {
			return nil, fmt.Errorf("invalid family, tier or effort for %s", k.Key)
		}
	}
	for alias, target := range mf.Aliases {
		if alias == "" || keys[alias] || !keys[target] {
			return nil, fmt.Errorf("invalid alias %s -> %s", alias, target)
		}
	}
	checkTargets := func(label string, targets []string) error {
		for _, k := range targets {
			if !keys[k] {
				return fmt.Errorf("%s: unknown target %s", label, k)
			}
		}
		return nil
	}
	for name, chain := range mf.Fallbacks {
		if len(chain) == 0 {
			return nil, fmt.Errorf("empty fallback chain %s", name)
		}
		if err := checkTargets(name, chain); err != nil {
			return nil, err
		}
	}
	for key, targets := range mf.Rules.FallbackSkip {
		if !keys[key] {
			return nil, fmt.Errorf("unknown fallback rule key %s", key)
		}
		if err := checkTargets(key, targets); err != nil {
			return nil, err
		}
	}
	for key, env := range mf.Rules.LegacyModelEnv {
		if !keys[key] || env == "" {
			return nil, fmt.Errorf("invalid legacy env rule %s", key)
		}
	}
	if err := checkTargets("neutral", []string{mf.Rules.NeutralKey}); err != nil {
		return nil, err
	}
	if err := checkTargets("adversarial", mf.Rules.AdversarialExclude); err != nil {
		return nil, err
	}
	return &mf, nil
}
func mustManifest() *modelManifest {
	mf, err := loadManifest(embeddedModels)
	if err != nil {
		panic(err)
	}
	return mf
}
func (mf *modelManifest) catalog() ([]Model, error) {
	out := make([]Model, 0, len(mf.Keys))
	for _, k := range mf.Keys {
		id, ok := mf.Models[k.Model]
		if !ok {
			return nil, fmt.Errorf("unknown model name %s", k.Model)
		}
		out = append(out, Model{
			Key: k.Key, Kind: k.Kind, Family: k.Family, Tier: k.Tier, Name: k.Model,
			Cost: k.Cost, Summary: k.Use, Default: id, Effort: k.Effort,
			claudeEffortFromName: k.Kind == "claude" && k.Effort == "",
		})
	}
	return out, nil
}

type modelOverlay struct {
	Version *int              `yaml:"version"`
	Models  map[string]string `yaml:"models"`
	Keys    []struct {
		Key    string  `yaml:"key"`
		Effort *string `yaml:"effort"`
	} `yaml:"keys"`
}

func readModelOverlay() (*modelOverlay, error) {
	path := os.Getenv("ORCH_MODELS_FILE")
	if path == "" {
		path = filepath.Join(orchHome(), "models.yaml")
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &modelOverlay{}, nil
	}
	if err != nil {
		return nil, err
	}
	var ov modelOverlay
	if err := decodeModels(data, &ov); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if ov.Version != nil && *ov.Version != 1 {
		return nil, fmt.Errorf("%s: unsupported overlay version %d", path, *ov.Version)
	}
	for name, id := range ov.Models {
		if _, ok := embeddedManifest.Models[name]; !ok {
			return nil, fmt.Errorf("%s: unknown model name %s", path, name)
		}
		if !validModelID(id) {
			return nil, fmt.Errorf("%s: invalid model id %q", path, id)
		}
	}
	seen := map[string]bool{}
	for _, k := range ov.Keys {
		found := false
		embeddedEffort := ""
		for _, m := range catalog {
			if m.Key == k.Key {
				found = true
				embeddedEffort = m.Effort
				break
			}
		}
		if !found || seen[k.Key] || k.Effort == nil || !validEffort(*k.Effort) || (*k.Effort == "" && embeddedEffort != "") {
			return nil, fmt.Errorf("%s: invalid or duplicate effort override for %q", path, k.Key)
		}
		seen[k.Key] = true
	}
	return &ov, nil
}

// resolveModel applies the shared model-name overlay, then the existing per-key env overrides.
// It leaves the embedded catalog immutable, so reads never leak settings into later commands.
func resolveModel(m Model) (Model, string, string, error) {
	if m.resolvedID != "" {
		return m, m.resolvedID, m.resolvedSource, nil
	}
	// Start from immutable defaults even if the caller retained a previously resolved entry.
	for _, base := range catalog {
		if base.Key == m.Key {
			m = base
			break
		}
	}
	ov, err := readModelOverlay()
	if err != nil {
		return m, "", "", err
	}
	source := "embedded"
	if id, ok := ov.Models[m.Name]; ok {
		m.Default = id
		source = "overlay"
	}
	for _, k := range ov.Keys {
		if k.Key == m.Key {
			m.Effort = *k.Effort
		}
	}
	env := modelVar(m)
	id := strings.TrimSpace(os.Getenv(env))
	if legacy := embeddedManifest.Rules.LegacyModelEnv[m.Key]; id == "" && legacy != "" {
		env = legacy
		id = strings.TrimSpace(os.Getenv(env))
	}
	if id != "" {
		if !validModelID(id) {
			return m, "", "", fmt.Errorf("%s=%q is not a valid model id", env, id)
		}
		return m, id, "env", nil
	}
	return m, m.Default, source, nil
}
func resolvedModel(m Model) (string, string, error) {
	_, id, source, err := resolveModel(m)
	return id, source, err
}

func freezeModel(m Model) (Model, string, string, error) {
	m, id, source, err := resolveModel(m)
	if err == nil {
		m.resolvedID, m.resolvedSource = id, source
	}
	return m, id, source, err
}

type modelJSON struct {
	Key     string `json:"key"`
	Kind    string `json:"kind"`
	Family  string `json:"family"`
	Tier    string `json:"tier"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
	Display string `json:"display"`
}

var claudeDisplayRe = regexp.MustCompile(`^claude-(opus|sonnet|haiku|fable)-(\d+)(?:-(\d+))?$`)

func displayModelID(m Model, id string) string {
	if m.Kind != "claude" {
		return id
	}
	g := claudeNameRe.FindStringSubmatch(id)
	effort := effectiveClaudeEffort(m, id, m.resolvedSource)
	if g == nil || effort == "" {
		return id
	}
	name := g[1] + "-" + g[2]
	if g[3] != "" {
		name += "." + g[3]
	}
	return name + "-" + effort
}

func modelDisplay(id string) string {
	id = strings.ToLower(id)
	if g := claudeDisplayRe.FindStringSubmatch(id); g != nil {
		name := g[1] + "-" + g[2]
		if g[3] != "" {
			name += "." + g[3]
		}
		return name
	}
	return id
}

func modelsJSON() ([]modelJSON, error) {
	out := make([]modelJSON, 0, len(catalog))
	for _, m := range catalog {
		m, id, _, err := freezeModel(m)
		if err != nil {
			return nil, err
		}
		args, err := modelArgs(m)
		if err != nil {
			return nil, err
		}
		entry := modelJSON{Key: m.Key, Kind: m.Kind, Family: m.Family, Tier: m.Tier, Model: args[1]}
		for i := 2; i+1 < len(args); i += 2 {
			switch args[i] {
			case "--effort":
				entry.Effort = args[i+1]
			case "-c":
				const prefix = "model_reasoning_effort="
				if strings.HasPrefix(args[i+1], prefix) {
					entry.Effort = strings.Trim(strings.TrimPrefix(args[i+1], prefix), `"`)
				}
			}
		}
		entry.Display = displayModelID(m, id)
		if m.Kind != "claude" {
			entry.Display = modelDisplay(entry.Model)
		}
		out = append(out, entry)
	}
	return out, nil
}

// defaultPurposeChains lists, per role, the chains searched in order for a worker spawned without a purpose.
var defaultPurposeChains = map[string][]string{
	roleProduce: {"mech-impl", "impl", "hard-impl", "docs", "alt"},
	roleRecon:   {"explore", "extract", "analysis", "web", "synthesis"},
}

// defaultPurpose returns the first listed chain for the role that contains the key, or "".
func defaultPurpose(role, key string) string {
	key = canonicalModelKey(key)
	for _, name := range defaultPurposeChains[role] {
		for _, k := range chains[name] {
			if canonicalModelKey(k) == key {
				return name
			}
		}
	}
	return ""
}

// validDefaultPurpose drops the default when it would fail a purpose-dependent check
// that an empty purpose passes, so a spawn valid without a purpose stays valid.
func validDefaultPurpose(key, role string) string {
	return keepPurposeIfValid(key, role, defaultPurpose(role, key))
}

func keepPurposeIfValid(key, role, purpose string) string {
	if purpose != "" && checkFrontierUse(key, role, purpose) != nil && checkFrontierUse(key, role, "") == nil {
		return ""
	}
	return purpose
}
