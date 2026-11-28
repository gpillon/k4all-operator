package readiness

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"sync"

	"github.com/google/cel-go/cel"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// RulesAPIVersion is the apiVersion of a rule file: a file format, not a CRD.
const RulesAPIVersion = "drain-rules.k4all.magesgate.com/v1"

// A rule file. For example:
//
//	apiVersion: drain-rules.k4all.magesgate.com/v1
//	rules:
//	  - id: CNPGSingleInstance          # the finding kind it produces (API: never renamed)
//	    severity: Blocks                # Blocks, Disrupts or Info
//	    when: >-                        # CEL, bool, over the Facts of one pod
//	      pod.metadata.labels[?'cnpg.io/instanceRole'].orValue('') == 'primary' && ...
//	    supersedes: [PDBNeverAllows]    # kinds dropped for the same pod when it matches
//	    expectedDenial: '...'           # a webhook's denial sent on purpose: not a blocker
//	    object: owner                   # the finding's object: pod (default), owner, vm, pdb
//	    message: "'single-instance ...' + pod.metadata.name"   # CEL, string; cut at 256 characters
//	    remediations: [cnpg-maintenance-window]                 # catalog ids, offered in order
//	remediations:                       # catalog entries
//	  - id: cnpg-maintenance-window
//	    title: CNPG maintenance window for the hop
//	    risk: Downtime                  # None or Downtime
//	    defaultMode: ask                # auto (only with autoAllowed), ask or "off" (quoted: YAML reads off as false)
//	    autoAllowed: true
//	    target: owner                   # pod, owner, vm, pdb, or object (the finding's)
//	    action: {type: MergePatch, set: {spec: {nodeMaintenanceWindow: {inProgress: true}}}}
//	    readyWhen: "!pdbs.exists(b, b.neverAllows)"   # CEL, bool, on fresh facts
//	    readyTimeoutMinutes: 10                       # 10 when left out
//	    restoreWhen: node.done
//	    restoredWhen: owner.status.readyInstances == owner.spec.instances
//	    summary: the database is down until the node is back
//	    for: [PDBNeverAllows]           # built-in kinds it is offered for, after a rule's own list
//	    offerWhen: "..."                # CEL, bool: offered for those kinds only when true
//	cephHealthAllowlist: [RECENT_CRASH] # Ceph checks a HEALTH_WARN may have and still pass
//
// Every id is unique across the files. A file that does not follow the
// format, a rule naming an unknown remediation, or a kind no rule or
// built-in produces, fails to load. A rule or entry whose CEL does not
// compile is skipped and named in RuleSet.Problems.
type ruleFile struct {
	APIVersion          string            `json:"apiVersion"`
	Rules               []RuleSpec        `json:"rules,omitempty"`
	Remediations        []RemediationSpec `json:"remediations,omitempty"`
	CephHealthAllowlist []string          `json:"cephHealthAllowlist,omitempty"`
}

// RuleSpec is a rule as written in its file.
type RuleSpec struct {
	ID             string                        `json:"id"`
	Severity       k4allv1alpha1.FindingSeverity `json:"severity"`
	When           string                        `json:"when"`
	Supersedes     []string                      `json:"supersedes,omitempty"`
	ExpectedDenial string                        `json:"expectedDenial,omitempty"`
	Object         string                        `json:"object,omitempty"`
	Message        string                        `json:"message"`
	Remediations   []string                      `json:"remediations,omitempty"`
}

// RemediationSpec is a catalog entry as written in its file.
type RemediationSpec struct {
	ID                  string                        `json:"id"`
	Title               string                        `json:"title"`
	Risk                k4allv1alpha1.RemediationRisk `json:"risk"`
	DefaultMode         k4allv1alpha1.RemediationMode `json:"defaultMode"`
	AutoAllowed         bool                          `json:"autoAllowed,omitempty"`
	Target              string                        `json:"target"`
	Action              Action                        `json:"action"`
	ReadyWhen           string                        `json:"readyWhen,omitempty"`
	ReadyTimeoutMinutes *int32                        `json:"readyTimeoutMinutes,omitempty"`
	RestoreWhen         string                        `json:"restoreWhen,omitempty"`
	RestoredWhen        string                        `json:"restoredWhen,omitempty"`
	Summary             string                        `json:"summary,omitempty"`
	For                 []string                      `json:"for,omitempty"`
	OfferWhen           string                        `json:"offerWhen,omitempty"`
}

// Action is a catalog entry's action: a primitive the operator implements
// (ActionTypes) and its static parameters, which the primitive reads.
type Action struct {
	Type   string
	Params map[string]any
}

// ActionTypes are the action primitives a catalog entry may name.
var ActionTypes = []string{"MergePatch", "Scale", "PDBRelax", "VMStop", "VMMigrate", "WaitFor", "Acknowledge"}

// UnmarshalJSON reads {type: ..., <params>...}.
func (a *Action) UnmarshalJSON(b []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	t, _ := raw["type"].(string)
	delete(raw, "type")
	a.Type, a.Params = t, raw
	return nil
}

// MarshalJSON writes the action as it was read.
func (a Action) MarshalJSON() ([]byte, error) {
	out := map[string]any{"type": a.Type}
	for k, v := range a.Params {
		out[k] = v
	}
	return json.Marshal(out)
}

// The facts a rule's object or a remediation's target can name.
const (
	factPod    = "pod"
	factOwner  = "owner"
	factVM     = "vm"
	factPDB    = "pdb"
	factObject = "object"
)

// DefaultReadyTimeoutMinutes is a catalog entry's readyTimeoutMinutes when
// left out.
const DefaultReadyTimeoutMinutes = 10

// Rule is a rule that compiled.
type Rule struct {
	RuleSpec
	// The file it came from.
	File    string
	when    *expression
	message *expression
}

// Remediation is a catalog entry that compiled.
type Remediation struct {
	RemediationSpec
	// The file it came from.
	File string
	// Its conditions; nil when not set.
	ReadyWhenCond, RestoreWhenCond, RestoredWhenCond, OfferWhenCond *Condition
}

// ReadyTimeout is readyTimeoutMinutes, DefaultReadyTimeoutMinutes when left out.
func (r *Remediation) ReadyTimeout() int32 {
	if r.ReadyTimeoutMinutes == nil {
		return DefaultReadyTimeoutMinutes
	}
	return *r.ReadyTimeoutMinutes
}

// Problem is a rule or catalog entry that does not work: it did not compile
// (skipped), or an evaluation failed (no finding for that object). The
// ClusterUpgrade condition RulesInvalid names them.
type Problem struct {
	// The rule's or entry's id.
	ID   string
	File string
	// k4allv1alpha1.ReasonRuleCompileError or ReasonRuleEvaluationError.
	Reason  string
	Message string
}

func (p Problem) String() string {
	return fmt.Sprintf("%s (%s): %s", p.ID, p.File, p.Message)
}

// RuleSet is the rules and the catalog, loaded and compiled.
type RuleSet struct {
	// The rules that compiled, in file order.
	Rules []*Rule
	// The catalog entries that compiled, in file order.
	Remediations []*Remediation
	// Ceph health checks a HEALTH_WARN may have and still pass.
	CephHealthAllowlist []string
	// The rules and entries that did not compile, skipped.
	Problems []Problem

	byID map[string]*Remediation
}

// Remediation returns the catalog entry id, nil when there is none.
func (rs *RuleSet) Remediation(id string) *Remediation {
	return rs.byID[id]
}

//go:embed rules/*.yaml
var builtinRules embed.FS

var builtin = sync.OnceValues(func() (*RuleSet, error) {
	sub, err := fs.Sub(builtinRules, "rules")
	if err != nil {
		return nil, err
	}
	return Load(sub)
})

// Builtin is the rule set embedded in the operator (rules/*.yaml), loaded
// once. Its tests make sure it loads and every rule compiles.
func Builtin() (*RuleSet, error) { return builtin() }

var (
	ruleIDPattern        = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	remediationIDPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	cephCheckPattern     = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
)

// Load reads every *.yaml file at the root of fsys, by name.
func Load(fsys fs.FS) (*RuleSet, error) {
	names, err := fs.Glob(fsys, "*.yaml")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	type fileRule struct {
		RuleSpec
		file string
	}
	type fileRemediation struct {
		RemediationSpec
		file string
	}
	var rules []fileRule
	var remediations []fileRemediation
	var allow []string
	var errs []error
	for _, name := range names {
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		f := ruleFile{}
		if err := yaml.UnmarshalStrict(b, &f); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if f.APIVersion != RulesAPIVersion {
			errs = append(errs, fmt.Errorf("%s: apiVersion is %q, not %s", name, f.APIVersion, RulesAPIVersion))
			continue
		}
		for _, r := range f.Rules {
			rules = append(rules, fileRule{r, name})
		}
		for _, r := range f.Remediations {
			remediations = append(remediations, fileRemediation{r, name})
		}
		for _, c := range f.CephHealthAllowlist {
			if !cephCheckPattern.MatchString(c) {
				errs = append(errs, fmt.Errorf("%s: cephHealthAllowlist: %q is no Ceph health check name", name, c))
			}
			if !slices.Contains(allow, c) {
				allow = append(allow, c)
			}
		}
	}

	kinds := map[string]bool{}
	for k := range builtinKinds {
		kinds[k] = true
	}
	ids := map[string]string{}
	for _, r := range rules {
		if prev, ok := ids[r.ID]; ok {
			errs = append(errs, fmt.Errorf("%s: rule %s: the id is taken in %s", r.file, r.ID, prev))
		}
		ids[r.ID] = r.file
		kinds[r.ID] = true
	}
	catalog := map[string]string{}
	for _, r := range remediations {
		if prev, ok := catalog[r.ID]; ok {
			errs = append(errs, fmt.Errorf("%s: remediation %s: the id is taken in %s", r.file, r.ID, prev))
		}
		catalog[r.ID] = r.file
	}
	for _, r := range rules {
		errs = append(errs, validateRule(r.RuleSpec, kinds, catalog, r.file)...)
	}
	for _, r := range remediations {
		errs = append(errs, validateRemediation(r.RemediationSpec, kinds, r.file)...)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	rs := &RuleSet{CephHealthAllowlist: allow, byID: map[string]*Remediation{}}
	for _, r := range remediations {
		entry, err := compileRemediation(r.RemediationSpec, r.file)
		if err != nil {
			rs.Problems = append(rs.Problems, Problem{ID: r.ID, File: r.file,
				Reason: k4allv1alpha1.ReasonRuleCompileError, Message: err.Error()})
			continue
		}
		rs.Remediations = append(rs.Remediations, entry)
		rs.byID[entry.ID] = entry
	}
	for _, r := range rules {
		rule, err := compileRule(r.RuleSpec, r.file)
		if err != nil {
			rs.Problems = append(rs.Problems, Problem{ID: r.ID, File: r.file,
				Reason: k4allv1alpha1.ReasonRuleCompileError, Message: err.Error()})
			continue
		}
		rs.Rules = append(rs.Rules, rule)
	}
	return rs, nil
}

func validateRule(r RuleSpec, kinds map[string]bool, catalog map[string]string, file string) []error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: rule %s: %s", file, r.ID, fmt.Sprintf(format, args...)))
	}
	if !ruleIDPattern.MatchString(r.ID) {
		bad("the id must be a finding kind, as CNPGSingleInstance")
	}
	if builtinKinds[r.ID] {
		bad("the id is a kind the operator computes")
	}
	switch r.Severity {
	case k4allv1alpha1.FindingBlocks, k4allv1alpha1.FindingDisrupts, k4allv1alpha1.FindingInfo:
	default:
		bad("severity %q is not Blocks, Disrupts or Info", r.Severity)
	}
	if r.When == "" {
		bad("when is empty")
	}
	if r.Message == "" {
		bad("message is empty")
	}
	switch r.Object {
	case "", factPod, factOwner, factVM, factPDB:
	default:
		bad("object %q is not pod, owner, vm or pdb", r.Object)
	}
	for _, k := range r.Supersedes {
		if !kinds[k] {
			bad("supersedes %s, a kind nothing produces", k)
		}
	}
	for _, id := range r.Remediations {
		if _, ok := catalog[id]; !ok {
			bad("names remediation %s, which no catalog entry has", id)
		}
	}
	return errs
}

func validateRemediation(r RemediationSpec, kinds map[string]bool, file string) []error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: remediation %s: %s", file, r.ID, fmt.Sprintf(format, args...)))
	}
	if !remediationIDPattern.MatchString(r.ID) {
		bad("the id must be lower-case words with dashes, as cnpg-maintenance-window")
	}
	if r.Title == "" {
		bad("title is empty")
	}
	switch r.Risk {
	case k4allv1alpha1.RemediationRiskNone, k4allv1alpha1.RemediationRiskDowntime:
	default:
		bad("risk %q is not None or Downtime", r.Risk)
	}
	switch r.DefaultMode {
	case k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeOff:
	case k4allv1alpha1.RemediationModeAuto:
		if !r.AutoAllowed {
			bad("defaultMode is auto, but autoAllowed is not set")
		}
	case "false":
		bad(`defaultMode is false: quote "off", which YAML reads as false unquoted`)
	default:
		bad("defaultMode %q is not auto, ask or off", r.DefaultMode)
	}
	switch r.Target {
	case factPod, factOwner, factVM, factPDB, factObject:
	default:
		bad("target %q is not pod, owner, vm, pdb or object", r.Target)
	}
	if !slices.Contains(ActionTypes, r.Action.Type) {
		bad("action type %q is none of %v", r.Action.Type, ActionTypes)
	}
	if r.Action.Type == "MergePatch" {
		if _, ok := r.Action.Params["set"].(map[string]any); !ok {
			bad("a MergePatch action needs set, an object")
		}
	}
	if r.ReadyTimeoutMinutes != nil && *r.ReadyTimeoutMinutes < 1 {
		bad("readyTimeoutMinutes must be at least 1")
	}
	for _, k := range r.For {
		if !kinds[k] {
			bad("is for %s, a kind nothing produces", k)
		}
	}
	if r.OfferWhen != "" && len(r.For) == 0 {
		bad("offerWhen without for")
	}
	return errs
}

func compileRule(r RuleSpec, file string) (*Rule, error) {
	when, err := compile(r.When, cel.BoolType)
	if err != nil {
		return nil, fmt.Errorf("when: %w", err)
	}
	message, err := compile(r.Message, cel.StringType)
	if err != nil {
		return nil, fmt.Errorf("message: %w", err)
	}
	if r.Object == "" {
		r.Object = factPod
	}
	return &Rule{RuleSpec: r, File: file, when: when, message: message}, nil
}

func compileRemediation(r RemediationSpec, file string) (*Remediation, error) {
	entry := &Remediation{RemediationSpec: r, File: file}
	for _, c := range []struct {
		name   string
		source string
		into   **Condition
	}{
		{"readyWhen", r.ReadyWhen, &entry.ReadyWhenCond},
		{"restoreWhen", r.RestoreWhen, &entry.RestoreWhenCond},
		{"restoredWhen", r.RestoredWhen, &entry.RestoredWhenCond},
		{"offerWhen", r.OfferWhen, &entry.OfferWhenCond},
	} {
		if c.source == "" {
			continue
		}
		e, err := compile(c.source, cel.BoolType)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.name, err)
		}
		*c.into = &Condition{expr: e}
	}
	return entry, nil
}
