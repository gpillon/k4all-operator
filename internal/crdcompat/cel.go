package crdcompat

import (
	"errors"
	"fmt"
	"sync"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/common/types"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiserver/pkg/cel/environment"
)

// celEnv is the CEL environment of CRD validation rules (k8s.io/apiserver's
// base environment, every library version), with self and oldSelf of any
// type: the check needs no types, only which fields are there.
var celEnv = sync.OnceValues(func() (*cel.Env, error) {
	base, err := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()).Env(environment.StoredExpressions)
	if err != nil {
		return nil, err
	}
	return base.Extend(cel.Variable("self", cel.DynType), cel.Variable("oldSelf", cel.DynType))
})

// failsOnlyWithNewFields returns nil when rule, a new CEL rule on the
// existing field whose schemas are o (the release before) and n (this
// one), can fail only when a field new in n is set: evaluated on an object
// of the release before (each new field absent, each old field any value,
// oldSelf any value), it is true. Otherwise it says why not.
//
// The fields are the direct fields of the object the rule is on: a rule
// that reads a new field deeper down (self.a.new) depends on the old
// field a, and is refused. Such a rule belongs on a's schema.
func failsOnlyWithNewFields(rule string, o, n *apiextensionsv1.JSONSchemaProps) error {
	env, err := celEnv()
	if err != nil {
		return err
	}
	ast, iss := env.Compile(rule)
	if iss.Err() != nil {
		return fmt.Errorf("it does not compile: %w", iss.Err())
	}
	prg, err := env.Program(ast, cel.EvalOptions(cel.OptPartialEval))
	if err != nil {
		return err
	}
	// self as an object of the release before: an object without the new
	// fields whose old fields are unknown. Anything else (a map, a list, a
	// scalar, an object that keeps unknown fields) is unknown as a whole.
	unknowns := []*cel.AttributePatternType{cel.AttributePattern("oldSelf")}
	if n.Type == "object" && len(o.Properties) > 0 && !isTrue(o.XPreserveUnknownFields) &&
		(o.AdditionalProperties == nil || (!o.AdditionalProperties.Allows && o.AdditionalProperties.Schema == nil)) {
		for _, k := range sortedKeys(o.Properties) {
			unknowns = append(unknowns, cel.AttributePattern("self").QualString(k))
		}
	} else {
		unknowns = append(unknowns, cel.AttributePattern("self"))
	}
	vars, err := cel.PartialVars(map[string]any{"self": map[string]any{}}, unknowns...)
	if err != nil {
		return err
	}
	out, _, err := prg.Eval(vars)
	switch {
	case err != nil:
		return fmt.Errorf("on an object of the release before it fails with %q", err)
	case types.IsUnknown(out):
		return errors.New("it can fail on an object of the release before (it reads its fields where no new field is set)")
	case out != types.True:
		return fmt.Errorf("it is %v on an object of the release before", out)
	}
	return nil
}
