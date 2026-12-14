package hooks

import (
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// veleroArgLists are the chart's argument lists the hook puts the flags of
// its ConfigMaps in: the server's and the node agent's.
var veleroArgLists = [][]string{
	{"configuration", "extraArgs"},
	{"nodeAgent", "extraArgs"},
}

// MergeOverride layers componentOverrides.velero on the hook's values. Helm
// replaces lists, so an override with configuration.extraArgs or
// nodeAgent.extraArgs dropped the flags of the ConfigMaps Velero reads
// (Velero then ran without them, silently: no global volume policy, no
// privileged file copy), and one with initContainers the release's plugins.
// The override adds to these lists instead:
//   - extraArgs merge by flag (--name=value, or --name and the next element
//     when that is no flag): a flag the override sets takes the place of the
//     hook's and the release's values of it, which it may so change; every
//     other argument stays, the override's after them;
//   - initContainers merge by name, as Headlamp's plugins
//     (mergeByKey): an override entry takes the place of the release's
//     entry with its name, the others come after the release's. k4all pins
//     the versions of its plugins: an override entry that runs the image
//     repository of the release's entry with its name is a copy of it, and
//     the release's stays (another repository, a mirror, replaces it).
//     Without virt, no kubevirt-velero-plugin, whoever names it.
//
// An empty list in the override empties the list, as with Helm: the
// ConfigMap flags, or the plugins, are then gone. A null keeps the hook's
// list. The lists are merged as they stand once the override's values and
// helmArgs are applied, so a helmArgs that sets one of them adds to it too.
func (h *VeleroHook) MergeOverride(spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	_ HeldFeatures, values map[string]interface{}, override k4allv1alpha1.ComponentOverride) (map[string]interface{}, error) {
	release, err := releaseValues(spec)
	if err != nil {
		return nil, err
	}
	// The hook's lists, as PreInstall made them: a helmArgs changes values
	// in place.
	hookArgs := make([][]interface{}, len(veleroArgLists))
	for i, path := range veleroArgLists {
		list, _, _ := unstructured.NestedFieldNoCopy(values, path...)
		if args, ok := list.([]interface{}); ok {
			hookArgs[i] = slices.Clone(args)
		}
	}
	out, err := engine.ApplyOverride(values, override)
	if err != nil {
		return nil, err
	}
	for i, path := range veleroArgLists {
		now, _, _ := unstructured.NestedFieldNoCopy(out, path...)
		switch args, isList := now.([]interface{}); {
		case isList && len(args) == 0: // as with Helm: no arguments
		case isList:
			setPath(out, mergeArgs(hookArgs[i], args), path...)
		case hookArgs[i] != nil: // null, or the override took the list away with its map
			setPath(out, hookArgs[i], path...)
		}
	}

	base := veleroInitContainers(release, config)
	now, present := out["initContainers"]
	switch inits, isList := now.([]interface{}); {
	case isList && len(inits) == 0: // as with Helm: no plugins
	case isList:
		out["initContainers"] = withoutVirtPlugin(mergeByKey(base, inits, "name", true), config)
	case present && base != nil: // null
		out["initContainers"] = base
	}
	return out, nil
}

// HeldFeaturesUsed implements OverrideMerger: Velero's values follow no held
// feature.
func (h *VeleroHook) HeldFeaturesUsed(HeldFeatures) HeldFeatures {
	return nil
}

// veleroInitContainers are the release's initContainers (the plugins), the
// KubeVirt plugin left out unless virt is on; nil when the release has none.
func veleroInitContainers(release map[string]interface{}, config k4allv1alpha1.ClusterConfigSpec) []interface{} {
	inits, ok := release["initContainers"].([]interface{})
	if !ok {
		return nil
	}
	return withoutVirtPlugin(inits, config)
}

// withoutVirtPlugin is inits without kubevirt-velero-plugin unless virt is
// on.
func withoutVirtPlugin(inits []interface{}, config k4allv1alpha1.ClusterConfigSpec) []interface{} {
	if engine.FeatureEnabled(engine.FeatureVirt, config) {
		return inits
	}
	kept := make([]interface{}, 0, len(inits))
	for _, c := range inits {
		if entryName(c) != kubevirtVeleroPlugin {
			kept = append(kept, c)
		}
	}
	return kept
}

// releaseList is the list at path in the release's values; none when there
// is none.
func releaseList(release map[string]interface{}, path ...string) []interface{} {
	list, _, _ := unstructured.NestedSlice(release, path...)
	return list
}

func stringsList(s []string) []interface{} {
	out := make([]interface{}, 0, len(s))
	for _, v := range s {
		out = append(out, v)
	}
	return out
}

// setPath sets value at path in m, copying the maps on the way:
// ApplyOverride shares with the PreInstall values the maps the override
// does not touch.
func setPath(m map[string]interface{}, value interface{}, path ...string) {
	for _, key := range path[:len(path)-1] {
		next := map[string]interface{}{}
		if old, ok := m[key].(map[string]interface{}); ok {
			maps.Copy(next, old)
		}
		m[key] = next
		m = next
	}
	m[path[len(path)-1]] = value
}

// flagName is the name of a --flag=value or --flag argument.
func flagName(arg string) string {
	name, _, _ := strings.Cut(arg, "=")
	return name
}

// argument is one argument of an argument list: a flag with its value, in
// one element (--name=value) or two (--name, then an element that is no
// flag), or another element alone. name is the flag's, "" for no flag.
type argument struct {
	name     string
	elements []interface{}
}

// arguments splits an argument list into its arguments. A flag without
// "=" followed by an element that is no flag takes it as its value.
func arguments(list []interface{}) []argument {
	out := make([]argument, 0, len(list))
	for i := 0; i < len(list); i++ {
		s, isString := list[i].(string)
		if !isString || !strings.HasPrefix(s, "-") {
			out = append(out, argument{elements: list[i : i+1]})
			continue
		}
		arg := argument{name: flagName(s), elements: list[i : i+1]}
		if !strings.Contains(s, "=") && i+1 < len(list) {
			if next, ok := list[i+1].(string); ok && !strings.HasPrefix(next, "-") {
				arg.elements = list[i : i+2]
				i++
			}
		}
		out = append(out, arg)
	}
	return out
}

// mergeArgs is base without the arguments of the flags args sets, then
// args: the flags of args win, the other arguments of base stay.
func mergeArgs(base, args []interface{}) []interface{} {
	set := map[string]bool{}
	for _, a := range arguments(args) {
		if a.name != "" {
			set[a.name] = true
		}
	}
	out := make([]interface{}, 0, len(base)+len(args))
	for _, a := range arguments(base) {
		if a.name == "" || !set[a.name] {
			out = append(out, a.elements...)
		}
	}
	return append(out, args...)
}
