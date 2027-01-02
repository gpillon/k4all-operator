package hooks

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VeleroState is what the operator sees of Velero, for the VeleroReady
// condition. Read as unstructured, from the API server: no informer, and
// nothing fails without Velero's CRDs.
type VeleroState struct {
	// Namespace is Velero's namespace.
	Namespace string
	// Server is the server Deployment; nil when it is not there.
	Server *unstructured.Unstructured
	// NodeAgent is the node agent DaemonSet; nil when it is not there.
	NodeAgent *unstructured.Unstructured
	// StorageLocations are the BackupStorageLocations in Velero's namespace,
	// the only ones Velero uses; none without Velero's CRDs.
	StorageLocations []unstructured.Unstructured
}

// ReadVelero reads Velero's server, node agent and storage locations in
// namespace.
func ReadVelero(ctx context.Context, c client.Client, namespace string) (VeleroState, error) {
	state := VeleroState{Namespace: namespace}
	var err error
	if state.Server, err = getUnstructured(ctx, c, "apps/v1", "Deployment", namespace, VeleroServerDeployment); err != nil {
		return state, err
	}
	if state.NodeAgent, err = getUnstructured(ctx, c, "apps/v1", daemonSetKind, namespace, VeleroNodeAgentDaemonSet); err != nil {
		return state, err
	}
	state.StorageLocations, err = ReadVeleroLocations(ctx, c, namespace)
	return state, err
}

// ReadVeleroLocations lists the BackupStorageLocations in namespace, from
// the API server (one List, no informer); none without Velero's CRDs.
func ReadVeleroLocations(ctx context.Context, c client.Client, namespace string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(veleroAPIVersion)
	list.SetKind(veleroStorageLocationKind + "List")
	if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil {
		if kindNotServed(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list BackupStorageLocations in %s: %w", namespace, err)
	}
	return list.Items, nil
}

// VeleroNamespace is the namespace of the velero component: its namespace
// in the release, velero when it names none.
func VeleroNamespace(namespace string) string {
	if namespace != "" {
		return namespace
	}
	return veleroNamespace
}
