package engine

import (
	"sort"

	"github.com/Masterminds/semver/v3"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// UpgradeStep returns the spec to apply now to move a component from
// installedVersion towards spec.Version, and whether it is an intermediate
// step of spec.UpgradePath: the lowest path version strictly between the two.
// Fresh installs, downgrades and versions that are not semver go straight to
// spec.Version.
func UpgradeStep(spec k4allv1alpha1.ComponentSpec, installedVersion string) (k4allv1alpha1.ComponentSpec, bool) {
	installed, err := semver.NewVersion(installedVersion)
	if err != nil {
		return spec, false
	}
	target, err := semver.NewVersion(spec.Version)
	if err != nil {
		return spec, false
	}

	type candidate struct {
		version *semver.Version
		step    k4allv1alpha1.UpgradeStep
	}
	var between []candidate
	for _, step := range spec.UpgradePath {
		v, err := semver.NewVersion(step.Version)
		if err != nil {
			continue
		}
		if v.GreaterThan(installed) && v.LessThan(target) {
			between = append(between, candidate{version: v, step: step})
		}
	}
	if len(between) == 0 {
		return spec, false
	}
	sort.Slice(between, func(i, j int) bool { return between[i].version.LessThan(between[j].version) })

	return stepSpec(spec, between[0].step), true
}

// StepAt returns the spec of the intermediate step of spec.UpgradePath that
// is at version, and whether there is one: a path version equal to it and
// lower than spec.Version. It is what UpgradeStep returned when the
// component was moved to version.
func StepAt(spec k4allv1alpha1.ComponentSpec, version string) (k4allv1alpha1.ComponentSpec, bool) {
	at, err := semver.NewVersion(version)
	if err != nil {
		return spec, false
	}
	target, err := semver.NewVersion(spec.Version)
	if err != nil || !at.LessThan(target) {
		return spec, false
	}
	for _, step := range spec.UpgradePath {
		if v, err := semver.NewVersion(step.Version); err == nil && v.Equal(at) {
			return stepSpec(spec, step), true
		}
	}
	return spec, false
}

// stepSpec is spec as it is applied at step of its upgrade path.
func stepSpec(spec k4allv1alpha1.ComponentSpec, step k4allv1alpha1.UpgradeStep) k4allv1alpha1.ComponentSpec {
	out := spec
	out.Version = step.Version
	if step.HelmArgs != nil {
		out.HelmArgs = step.HelmArgs
	}
	if step.Values != nil {
		out.Values = step.Values
	}
	return out
}

// CompareVersions compares two semver versions ("v1.7.0" and "1.7.0" are the
// same): -1, 0 or 1, and false when either is not semver.
func CompareVersions(a, b string) (int, bool) {
	va, errA := semver.NewVersion(a)
	vb, errB := semver.NewVersion(b)
	if errA != nil || errB != nil {
		return 0, false
	}
	return va.Compare(vb), true
}
