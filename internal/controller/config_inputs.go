package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// componentConfig is the ClusterConfig spec in the appliedHash of a component
// with this hook: of what any hook reads (hookedConfig), what this one names
// (hooks.ConfigReader), all of it when it names nothing.
func componentConfig(hook hooks.Hook, config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	config = hookedConfig(config)
	if reader, ok := hook.(hooks.ConfigReader); ok {
		return reader.ConfigInputs(config)
	}
	return config
}

// adoptWholeConfigHash records hash for a component that an operator up to
// v0.8.x applied from the same inputs: its appliedHash covers the whole
// hookedConfig, and not only what the hook reads (componentConfig). So the
// upgrade from such an operator applies nothing again. It reads the cluster
// (hooks.ClusterInputs) only for a component that is not at hash. An error:
// the inputs cannot be read now, and nothing is to be applied.
func (r *ReleaseReconciler) adoptWholeConfigHash(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	held hooks.HeldFeatures, st *k4allv1alpha1.ComponentStatus, hash string,
) error {
	hook := r.hookReg.Get(name)
	if _, narrowed := hook.(hooks.ConfigReader); !narrowed || st.AppliedHash == "" || st.AppliedHash == hash {
		return nil
	}
	whole := r.hashInputs(name, spec, config, held, hookedConfig(config))
	if reader, ok := hook.(hooks.ClusterInputs); ok {
		inputs, err := reader.ClusterInputs(ctx, spec, config)
		if err != nil {
			return err
		}
		if inputs != "" { // as appliedHashWithInputs adds them
			sum := sha256.Sum256([]byte(whole + "\n" + inputs))
			whole = hex.EncodeToString(sum[:])
		}
	}
	if st.AppliedHash == whole {
		st.AppliedHash = hash
	}
	return nil
}
