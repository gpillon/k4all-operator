package crdcompat

import (
	"bytes"
	"fmt"
	"os"
	"slices"

	"github.com/Masterminds/semver/v3"
	"sigs.k8s.io/yaml"
)

// Acknowledgement is one change that is not additive, reviewed and decided
// for one minor: an entry of acknowledgements.yaml, which documents the
// fields.
type Acknowledgement struct {
	CRD       string `json:"crd"`
	Release   string `json:"release"`
	Change    string `json:"change"`
	Reason    string `json:"reason"`
	DecidedBy string `json:"decidedBy"`
}

func (a Acknowledgement) String() string {
	return fmt.Sprintf("the acknowledgement of %s: %s (%s)", a.CRD, a.Change, a.Release)
}

// ReadAcknowledgements reads the acknowledgements of a file: every field of
// an entry is required, its release is a minor, and no change is listed
// twice.
func ReadAcknowledgements(file string) ([]Acknowledgement, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return parseAcknowledgements(data)
}

func parseAcknowledgements(data []byte) ([]Acknowledgement, error) {
	var list struct {
		Acknowledgements []Acknowledgement `json:"acknowledgements"`
	}
	if err := yaml.UnmarshalStrict(bytes.TrimSpace(data), &list); err != nil {
		return nil, fmt.Errorf("the acknowledgements: %w", err)
	}
	for i, a := range list.Acknowledgements {
		for _, f := range []struct{ name, value string }{
			{"crd", a.CRD}, {"release", a.Release}, {"change", a.Change}, {"reason", a.Reason}, {"decidedBy", a.DecidedBy},
		} {
			if f.value == "" {
				return nil, fmt.Errorf("acknowledgement %d has no %s", i+1, f.name)
			}
		}
		v, err := semver.StrictNewVersion(trimV(a.Release))
		if err != nil || a.Release[0] != 'v' || v.Patch() != 0 || v.Prerelease() != "" || v.Metadata() != "" {
			return nil, fmt.Errorf("%s: the release is no minor (vX.Y.0): a change that is not additive ships in a minor", a)
		}
		if slices.ContainsFunc(list.Acknowledgements[:i], func(b Acknowledgement) bool {
			return a.CRD == b.CRD && a.Change == b.Change
		}) {
			return nil, fmt.Errorf("%s is there twice", a)
		}
	}
	return list.Acknowledgements, nil
}

// Judge holds the changes that are not additive against the acknowledgements.
// previous is the release the CRDs are compared with, building the version
// HEAD's tag builds, nil for an untagged HEAD, which builds the next release.
// acknowledged are the changes an acknowledgement covers; problems is what is
// wrong: a change nobody acknowledged, or acknowledged for another release,
// and an acknowledgement that is stale.
func Judge(changes []Violation, acks []Acknowledgement, previous, building *semver.Version) (acknowledged []Violation, problems []string) {
	used := make([]bool, len(acks))
	for _, c := range changes {
		i := slices.IndexFunc(acks, func(a Acknowledgement) bool { return a.CRD == c.CRD && a.Change == c.Change() })
		if i < 0 {
			problems = append(problems, fmt.Sprintf("not additive since v%s: %s", previous, c))
			continue
		}
		used[i] = true
		if why := notFor(acks[i], previous, building); why != "" {
			problems = append(problems, fmt.Sprintf("not additive since v%s: %s: %s", previous, c, why))
			continue
		}
		acknowledged = append(acknowledged, c)
	}
	for i, a := range acks {
		if used[i] {
			continue
		}
		why := notFor(a, previous, building)
		if why == "" {
			why = "the CRDs have no such change since v" + previous.String()
		}
		problems = append(problems, fmt.Sprintf("%s is stale: %s: remove it", a, why))
	}
	return acknowledged, problems
}

// notFor says why an acknowledgement does not count in the release that is
// built after previous, "" when it does.
func notFor(a Acknowledgement, previous, building *semver.Version) string {
	release := semver.MustParse(a.Release)
	if !release.GreaterThan(previous) {
		return a.Release + " is released"
	}
	if building != nil {
		if built := semver.New(building.Major(), building.Minor(), building.Patch(), "", ""); !built.Equal(release) {
			return fmt.Sprintf("it is acknowledged for %s only, and this is v%s", a.Release, building)
		}
	}
	return ""
}

func trimV(release string) string {
	if release != "" && release[0] == 'v' {
		return release[1:]
	}
	return release
}
