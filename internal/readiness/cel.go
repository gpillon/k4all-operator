package readiness

import (
	"errors"
	"fmt"
	"sync"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
)

// Facts are the variables of a rule's CEL expressions, for one pod the drain
// moves (or, for a finding about a node or the cluster, node and cluster
// only, the others empty):
//
//	pod             the Pod, as JSON (spec.nodeName is the node the check
//	                puts it on, for a pod an earlier drain moved)
//	owner           its top controller (CNPG Cluster, Deployment, VirtualMachine...)
//	workload        {kind, name, replicas, readyReplicas, byNode, hpa, gitops}
//	pdbs            [{name, allowed, healthy, expected, desired, here,
//	                  neverAllows, exhausted, owner: {kind, name}, rook,
//	                  allowedWithOneMore}]: rook, Rook manages the budget
//	                  (its owner, labels or namespace); allowedWithOneMore,
//	                  the disruptions it would allow with one more healthy pod
//	volumes         [{claim, storageClass, driver, accessModes, nodeBound, shared}]
//	vmi             {} for a pod that runs no VM, else {name, evictionStrategy,
//	                 liveMigratable, liveMigratableReason, clipboardHook,
//	                 hostDevices, hookSidecars, cpuModel, cpuVendor,
//	                 migrationTargets, restartTargets, runStrategy,
//	                 gracePeriodSeconds, migrates}
//	vm              the VirtualMachine; {} when there is none
//	placement       {restartTargets, pinned, stays: the drain leaves the pod on
//	                 the node, and it stops at the reboot}
//	namespacePods   [{metadata: {name, labels}, node, ready}]
//	node            {name, role, single, ready, done}
//	cluster         {nodes, schedulableOthers, kubevirt: {installed,
//	                 evictionStrategy}, ceph: {present, health, checks, osdHosts}}
//	evictionDryRun  {code, message} when one was sent, else {}
//
// Numbers are int64 or float64, lists []any and objects map[string]any.
type Facts map[string]any

// The names of the facts, the variables of every expression.
var factNames = []string{
	"pod", "owner", "workload", "pdbs", "volumes", "vmi", "vm", "placement",
	"namespacePods", "node", "cluster", "evictionDryRun",
}

// Cost limits. A static estimate says little over dynamic values, so each
// evaluation stops at a runtime cost (the API server's per-call limit), and
// the rules of one node share a budget (the API server's budget per request).
const (
	DefaultCostLimit  uint64 = celconfig.PerCallLimit
	DefaultNodeBudget uint64 = celconfig.RuntimeCELCostBudget
)

// celEnv is Kubernetes' CEL environment for new expressions, as
// ValidatingAdmissionPolicy uses it (optional types, strings, lists, regex,
// quantity...), at the library's default compatibility version, with the
// facts as dynamic values.
var celEnv = sync.OnceValues(func() (*cel.Env, error) {
	base, err := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()).Env(environment.NewExpressions)
	if err != nil {
		return nil, err
	}
	opts := make([]cel.EnvOption, 0, len(factNames))
	for _, name := range factNames {
		opts = append(opts, cel.Variable(name, cel.DynType))
	}
	return base.Extend(opts...)
})

// expression is a compiled CEL expression.
type expression struct {
	source string
	prg    cel.Program
}

// compile compiles source, an expression whose value must be of type want
// (or dynamic, checked when evaluated), with DefaultCostLimit for each
// evaluation.
func compile(source string, want *cel.Type) (*expression, error) {
	if source == "" {
		return nil, errors.New("empty expression")
	}
	env, err := celEnv()
	if err != nil {
		return nil, err
	}
	ast, iss := env.Compile(source)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if out := ast.OutputType(); !out.IsExactType(want) && !out.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("must be a %s, is a %s", want, out)
	}
	prg, err := env.Program(ast, cel.CostLimit(DefaultCostLimit))
	if err != nil {
		return nil, err
	}
	return &expression{source: source, prg: prg}, nil
}

// eval evaluates the expression on facts, and returns its value and cost.
// A cost over the limit is an error.
func (e *expression) eval(facts Facts) (any, uint64, error) {
	out, det, err := e.prg.Eval(map[string]any(facts))
	var cost uint64
	if det != nil && det.ActualCost() != nil {
		cost = *det.ActualCost()
	}
	if err != nil {
		return nil, cost, err
	}
	if types.IsError(out) {
		return nil, cost, fmt.Errorf("%v", out)
	}
	return out.Value(), cost, nil
}

func (e *expression) evalBool(facts Facts) (bool, uint64, error) {
	v, cost, err := e.eval(facts)
	if err != nil {
		return false, cost, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, cost, fmt.Errorf("is a %T, not a bool", v)
	}
	return b, cost, nil
}

func (e *expression) evalString(facts Facts) (string, uint64, error) {
	v, cost, err := e.eval(facts)
	if err != nil {
		return "", cost, err
	}
	s, ok := v.(string)
	if !ok {
		return "", cost, fmt.Errorf("is a %T, not a string", v)
	}
	return s, cost, nil
}

// Condition is a compiled CEL condition of a catalog entry (readyWhen,
// restoreWhen, restoredWhen, offerWhen).
type Condition struct {
	expr *expression
}

// String is the condition's source.
func (c *Condition) String() string { return c.expr.source }

// Eval evaluates the condition on facts, within the per-call cost limit.
func (c *Condition) Eval(facts Facts) (bool, error) {
	b, _, err := c.expr.evalBool(facts)
	return b, err
}
