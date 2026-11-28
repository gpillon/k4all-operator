package hooks

import (
	"context"
	"slices"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// ReadNFSStatus is status.features.nfs from what the cluster has: one entry
// per spec.features.nfs.classes entry, then the removed entries whose
// PersistentVolumes still exist (inSpec false), taken from previous (the
// status before) and from k4all's NFS classes still there. Nil without NFS:
// no spec.features.nfs, and no entry left before.
func ReadNFSStatus(ctx context.Context, c client.Client, config k4allv1alpha1.ClusterConfigSpec,
	previous *k4allv1alpha1.NFSStatus) (*k4allv1alpha1.NFSStatus, error) {
	if config.Features.NFS == nil && (previous == nil || len(previous.Classes) == 0) {
		return nil, nil
	}
	classes, err := listAll(ctx, c, "storage.k8s.io/v1", "StorageClass")
	if err != nil {
		return nil, err
	}
	ours := map[string]*unstructured.Unstructured{}
	foreign := map[string]bool{}
	for i := range classes {
		sc := &classes[i]
		if isNFSObject(sc, sc.GetName()) {
			ours[sc.GetName()] = sc
		} else {
			foreign[sc.GetName()] = true
		}
	}
	pvs, err := listAll(ctx, c, "v1", "PersistentVolume")
	if err != nil {
		return nil, err
	}
	volumes := map[string][]*unstructured.Unstructured{}
	for i := range pvs {
		pv := &pvs[i]
		if isProbeVolume(pv) {
			continue
		}
		class, _, _ := unstructured.NestedString(pv.Object, "spec", "storageClassName")
		volumes[class] = append(volumes[class], pv)
	}
	state := &nfsState{data: map[string]string{}}
	if u, err := getUnstructured(ctx, c, "v1", "ConfigMap", nfsNamespace, nfsStateConfigMap); err != nil {
		return nil, err
	} else if u != nil {
		state.data, _, _ = unstructured.NestedStringMap(u.Object, "data")
	}

	entry := func(name string, inSpec bool) k4allv1alpha1.NFSClassStatus {
		st := k4allv1alpha1.NFSClassStatus{Name: name, InSpec: inSpec}
		var options []string
		if sc, ok := ours[name]; ok {
			st.StorageClass = name
			options, _, _ = unstructured.NestedStringSlice(sc.Object, "mountOptions")
		}
		for _, pv := range volumes[name] {
			st.PersistentVolumes++
			have, _, _ := unstructured.NestedStringSlice(pv.Object, "spec", "mountOptions")
			if st.StorageClass != "" && !slices.Equal(have, options) {
				st.PersistentVolumesOtherOptions++
			}
		}
		if inSpec {
			st.Probe = probeStatus(readProbeRecord(state, name))
		}
		return st
	}

	status := &k4allv1alpha1.NFSStatus{}
	inSpec := map[string]bool{}
	for _, e := range nfsEntries(config) {
		inSpec[e.Name] = true
		status.Classes = append(status.Classes, entry(e.Name, true))
	}
	candidates := map[string]bool{}
	if previous != nil {
		for _, c := range previous.Classes {
			candidates[c.Name] = true
		}
	}
	for name := range ours {
		candidates[name] = true
	}
	var removed []string
	for name := range candidates {
		if !inSpec[name] && !foreign[name] && len(volumes[name]) > 0 {
			removed = append(removed, name)
		}
	}
	sort.Strings(removed)
	for _, name := range removed {
		status.Classes = append(status.Classes, entry(name, false))
	}
	if config.Features.NFS == nil && len(status.Classes) == 0 {
		return nil, nil
	}
	return status, nil
}

// probeStatus is the status of a probe record: its result, or while it
// measures, when it started and what it waits for.
func probeStatus(rec *probeRecord) *k4allv1alpha1.NFSProbeStatus {
	switch {
	case rec == nil:
		return nil
	case rec.measuring():
		return &k4allv1alpha1.NFSProbeStatus{
			Reachable: true,
			At:        metav1.NewTime(rec.Started.UTC().Truncate(time.Second)),
			Message:   "probe running: " + stepWords[rec.Step],
		}
	case rec.Result == nil:
		return nil
	}
	return &k4allv1alpha1.NFSProbeStatus{
		Reachable:  rec.Result.Reachable,
		Owners:     rec.Result.Owners,
		LabeledNFS: rec.Result.LabeledNFS,
		At:         metav1.NewTime(rec.Result.At.UTC().Truncate(time.Second)),
		Message:    rec.Result.Message,
	}
}
