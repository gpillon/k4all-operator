package readiness

import (
	"sort"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// objKey names an object of any kind.
type objKey struct {
	Group, Kind, Namespace, Name string
}

func (k objKey) ref() k4allv1alpha1.ObjectRef {
	return k4allv1alpha1.ObjectRef{Group: k.Group, Kind: k.Kind, Namespace: k.Namespace, Name: k.Name}
}

func (k objKey) String() string {
	if k.Namespace == "" {
		return k.Name
	}
	return k.Namespace + "/" + k.Name
}

func keyOf(apiVersion, kind, namespace, name string) objKey {
	gv, _ := schema.ParseGroupVersion(apiVersion)
	return objKey{Group: gv.Group, Kind: kind, Namespace: namespace, Name: name}
}

func podKey(p *corev1.Pod) objKey { return objKey{Kind: "Pod", Namespace: p.Namespace, Name: p.Name} }

// simPod is a pod where the simulation has it.
type simPod struct {
	pod *corev1.Pod
	// namespace/name.
	key string
	// The node the simulation has it on now, and the one it was on.
	node, home string
	// Its top controller (zero: it declares no controller) and that
	// object's JSON (a stub with apiVersion, kind and metadata when the
	// snapshot does not hold it).
	owner    objKey
	ownerObj map[string]any
	// No ownerReference is its controller: nothing recreates it.
	bare bool
	// A DaemonSet or static pod: it stays on its node, and stops at the
	// reboot.
	stays bool
	// Succeeded or Failed: it takes no room and the drain leaves it.
	finished bool
	// The operator's own pod.
	self bool

	requests  corev1.ResourceList
	affinity  nodeAffinity
	volumes   []podVolume
	hostPorts []hostPort
	// The VM it runs, for a virt-launcher pod.
	vm *vmInfo
	// VM shutdowns in this hop so far.
	shutdowns int
	// Gone for the rest of the hop: a VM that stays off.
	gone bool
	// Moved by an earlier drain of this hop.
	moved bool

	json map[string]any
}

func (p *simPod) running() bool {
	return p.pod.Status.Phase == corev1.PodRunning && p.pod.DeletionTimestamp == nil
}

func (p *simPod) ready() bool {
	for _, c := range p.pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// scheduled tells whether the scheduler sees the pod on its node: it is on
// one, and neither finished nor gone. The scheduler does not watch finished
// pods: they count for no affinity, anti-affinity, spread or host port.
func (p *simPod) scheduled() bool {
	return p.node != "" && !p.finished && !p.gone
}

// moves tells whether the drain moves the pod: not a DaemonSet, static,
// finished or terminating pod. The operator's own pod moves, last.
func (p *simPod) moves() bool {
	return !p.stays && !p.finished && p.pod.DeletionTimestamp == nil && !p.gone
}

// podVolume is a volume of a pod.
type podVolume struct {
	claim        string
	pvc          *corev1.PersistentVolumeClaim
	pv           *corev1.PersistentVolume
	storageClass string
	driver       string
	accessModes  []string
	// The PV's required node affinity; nil when it has none.
	affinity *nodeaffinity.NodeSelector
	emptyDir bool
}

func (v podVolume) shared() bool {
	for _, m := range v.accessModes {
		if m == string(corev1.ReadWriteMany) || m == string(corev1.ReadOnlyMany) {
			return true
		}
	}
	return false
}

// budget is a PodDisruptionBudget and its selector.
type budget struct {
	pdb *policyv1.PodDisruptionBudget
	// nil: the budget selects no pod (a null selector).
	selector labels.Selector
	owner    map[string]any
	// Rook manages it (rookManaged).
	rook bool
}

// rookManagedBy is the value of app.kubernetes.io/managed-by on the objects
// Rook makes, and rookClusterLabel Rook's label of a Ceph cluster's
// objects.
const (
	rookManagedBy    = "rook-ceph-operator"
	rookClusterLabel = "rook_cluster"
)

// rookManaged tells whether Rook manages the budget pdb: an owner reference
// to one of Rook's objects (Rook 1.21 makes the CephCluster the controller
// of its OSD budgets), Rook's labels, or else the namespace of a CephCluster
// (cephNamespaces): Rook 1.21 gives its mon and mgr budgets neither an owner
// nor a label. Rook sets those budgets itself (maxUnavailable 0 on the mons'
// while one is out of quorum), and k4all never relaxes them.
func rookManaged(pdb *policyv1.PodDisruptionBudget, cephNamespaces map[string]bool) bool {
	for _, o := range pdb.OwnerReferences {
		if gv, err := schema.ParseGroupVersion(o.APIVersion); err == nil && gv.Group == CephClusterGVK.Group {
			return true
		}
	}
	if pdb.Labels["app.kubernetes.io/managed-by"] == rookManagedBy || pdb.Labels[rookClusterLabel] != "" {
		return true
	}
	return cephNamespaces[pdb.Namespace]
}

// allowedWithOneMore is the disruptions the budget would allow with one more
// healthy pod of those it expects (what pdb-scale-up does), by the
// disruption controller's arithmetic on the status it wrote, percentages
// rounded up: minAvailable as a number gains one, as a percentage one unless
// it rounds up to every pod again (100%, or 90% of 2 pods); maxUnavailable as
// a number gains none, and as a percentage only when it rounds up to one pod
// more.
func allowedWithOneMore(pdb *policyv1.PodDisruptionBudget) int64 {
	s := pdb.Status
	expected, healthy := int(s.ExpectedPods)+1, int64(s.CurrentHealthy)+1
	desired := 0
	switch {
	case pdb.Spec.MaxUnavailable != nil:
		unavailable, err := intstr.GetScaledValueFromIntOrPercent(pdb.Spec.MaxUnavailable, expected, true)
		if err != nil {
			return int64(s.DisruptionsAllowed)
		}
		desired = max(expected-unavailable, 0)
	case pdb.Spec.MinAvailable != nil:
		available, err := intstr.GetScaledValueFromIntOrPercent(pdb.Spec.MinAvailable, expected, true)
		if err != nil {
			return int64(s.DisruptionsAllowed)
		}
		desired = available
	}
	return max(healthy-int64(desired), 0)
}

// expected is the pods the budget expects, as its status gives them, less,
// for minAvailable as a number, the pods of pods it selects that are
// terminating. The disruption controller counts every pod it selects in
// expectedPods then, a terminating one too, and none of those in
// currentHealthy: while the replica a put-back removes terminates, the
// budget reads short of a healthy pod, although it never lets the others
// go (#116). With maxUnavailable or a percentage, expectedPods is the
// scale of the pods' controllers, which a terminating pod is no longer
// part of.
func (b *budget) expected(pods []*simPod) int32 {
	n := b.pdb.Status.ExpectedPods
	if m := b.pdb.Spec.MinAvailable; b.pdb.Spec.MaxUnavailable != nil || m == nil || m.Type != intstr.Int {
		return n
	}
	for _, p := range pods {
		if p.pod.DeletionTimestamp != nil && b.selects(p) {
			n--
		}
	}
	return max(n, 0)
}

func (b *budget) key() objKey {
	return objKey{Group: "policy", Kind: "PodDisruptionBudget", Namespace: b.pdb.Namespace, Name: b.pdb.Name}
}

// observed tells whether the disruption controller has seen the budget's
// current spec: its status means something.
func (b *budget) observed() bool {
	return b.pdb.Status.ObservedGeneration >= b.pdb.Generation
}

func (b *budget) selects(p *simPod) bool {
	return b.selector != nil && p.pod.Namespace == b.pdb.Namespace && b.selector.Matches(labels.Set(p.pod.Labels))
}

// gated tells whether the eviction API checks the budget for p: a pod that
// is not running is deleted without a check; one that runs but is not
// ready goes when the budget is healthy, or always with AlwaysAllow.
func (b *budget) gated(p *simPod) bool {
	if !p.running() {
		return false
	}
	if p.ready() {
		return true
	}
	policy := b.pdb.Spec.UnhealthyPodEvictionPolicy
	if policy != nil && *policy == policyv1.AlwaysAllow {
		return false
	}
	return b.pdb.Status.CurrentHealthy < b.pdb.Status.DesiredHealthy
}

// state is the cluster as the simulation has it.
type state struct {
	snap      *Snapshot
	nodes     map[string]*corev1.Node
	nodeNames []string
	pods      []*simPod
	byKey     map[string]*simPod
	// Requests and pods of the pods on each node.
	used     map[string]corev1.ResourceList
	podCount map[string]int64
	// The pods with a required anti-affinity.
	antiAffine []*simPod
	// Owners: ReplicaSets, Deployments, StatefulSets, DaemonSets, VMIs, VMs,
	// CNPG Clusters, as JSON.
	objects    map[objKey]map[string]any
	budgets    []*budget
	hpaTargets map[objKey]bool
	pvcs       map[string]*corev1.PersistentVolumeClaim
	pvs        map[string]*corev1.PersistentVolume
	vmis       map[string]*unstructured.Unstructured
	vms        map[string]*unstructured.Unstructured
	kubevirt   map[string]any
}

func newState(s *Snapshot, self string) *state {
	st := &state{
		snap: s, nodes: map[string]*corev1.Node{}, byKey: map[string]*simPod{},
		used: map[string]corev1.ResourceList{}, podCount: map[string]int64{},
		objects: map[objKey]map[string]any{}, hpaTargets: map[objKey]bool{},
		pvcs: map[string]*corev1.PersistentVolumeClaim{}, pvs: map[string]*corev1.PersistentVolume{},
		vmis: map[string]*unstructured.Unstructured{}, vms: map[string]*unstructured.Unstructured{},
	}
	for i := range s.Nodes {
		n := &s.Nodes[i]
		st.nodes[n.Name] = n
		st.nodeNames = append(st.nodeNames, n.Name)
	}
	sort.Strings(st.nodeNames)
	for i := range s.PVCs {
		st.pvcs[s.PVCs[i].Namespace+"/"+s.PVCs[i].Name] = &s.PVCs[i]
	}
	for i := range s.PVs {
		st.pvs[s.PVs[i].Name] = &s.PVs[i]
	}
	st.indexOwners()
	for i := range s.HPAs {
		h := &s.HPAs[i]
		ref := h.Spec.ScaleTargetRef
		st.hpaTargets[keyOf(ref.APIVersion, ref.Kind, h.Namespace, ref.Name)] = true
	}
	cephNamespaces := map[string]bool{}
	for i := range s.CephClusters {
		cephNamespaces[s.CephClusters[i].GetNamespace()] = true
	}
	for i := range s.PDBs {
		b := &budget{pdb: &s.PDBs[i]}
		b.rook = rookManaged(b.pdb, cephNamespaces)
		if b.pdb.Spec.Selector != nil {
			if sel, err := metav1.LabelSelectorAsSelector(b.pdb.Spec.Selector); err == nil {
				b.selector = sel
			}
		}
		if c := metav1.GetControllerOf(b.pdb); c != nil {
			b.owner = map[string]any{"kind": c.Kind, "name": c.Name}
		} else {
			b.owner = map[string]any{}
		}
		st.budgets = append(st.budgets, b)
	}
	for i := range s.Pods {
		p := st.newSimPod(&s.Pods[i], self)
		st.pods = append(st.pods, p)
		st.byKey[p.key] = p
		if aff := p.pod.Spec.Affinity; aff != nil && aff.PodAntiAffinity != nil &&
			len(aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 {
			st.antiAffine = append(st.antiAffine, p)
		}
		st.take(p, p.node)
	}
	for _, p := range st.pods {
		if p.vm != nil {
			continue
		}
		if vmi := st.launches(p); vmi != nil {
			p.vm = st.newVMInfo(vmi)
		}
	}
	return st
}

// indexOwners puts every object a pod's owner chain can go through in
// objects, as JSON.
func (st *state) indexOwners() {
	s := st.snap
	const apiVersion = "apps/v1"
	put := func(kind string, obj runtime.Object) {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return
		}
		u["apiVersion"], u["kind"] = apiVersion, kind
		m, _ := u["metadata"].(map[string]any)
		ns, _ := m["namespace"].(string)
		name, _ := m["name"].(string)
		st.objects[keyOf(apiVersion, kind, ns, name)] = u
	}
	for i := range s.ReplicaSets {
		put("ReplicaSet", &s.ReplicaSets[i])
	}
	for i := range s.Deployments {
		put("Deployment", &s.Deployments[i])
	}
	for i := range s.StatefulSets {
		put("StatefulSet", &s.StatefulSets[i])
	}
	for i := range s.DaemonSets {
		put("DaemonSet", &s.DaemonSets[i])
	}
	for _, list := range [][]unstructured.Unstructured{s.VMIs, s.VMs, s.CNPGClusters} {
		for i := range list {
			u := &list[i]
			st.objects[keyOf(u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName())] = u.Object
		}
	}
	for i := range s.VMIs {
		st.vmis[s.VMIs[i].GetNamespace()+"/"+s.VMIs[i].GetName()] = &s.VMIs[i]
	}
	for i := range s.VMs {
		st.vms[s.VMs[i].GetNamespace()+"/"+s.VMs[i].GetName()] = &s.VMs[i]
	}
	if len(s.KubeVirts) > 0 {
		st.kubevirt = s.KubeVirts[0].Object
	}
}

func (st *state) newSimPod(pod *corev1.Pod, self string) *simPod {
	p := &simPod{pod: pod, key: pod.Namespace + "/" + pod.Name, node: pod.Spec.NodeName, home: pod.Spec.NodeName}
	p.self = p.key == self
	p.finished = pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	_, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]
	// A Node as controller, on a pod that is not static: a script the
	// operator runs there (NodeRunner). It ends by itself and is wanted
	// nowhere else, so the drain changes nothing for it.
	if c := metav1.GetControllerOf(pod); c != nil && !mirror && c.APIVersion == "v1" && c.Kind == "Node" {
		p.finished = true
	}
	p.stays = mirror
	for _, o := range pod.OwnerReferences {
		if o.Kind == "DaemonSet" {
			p.stays = true
		}
	}
	p.bare = metav1.GetControllerOf(pod) == nil && !mirror
	p.owner, p.ownerObj = st.topOwner(pod)
	p.requests = resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{})
	p.affinity = nodeAffinity{required: nodeaffinity.GetRequiredNodeAffinity(pod)}
	p.hostPorts = hostPorts(pod)
	for _, v := range pod.Spec.Volumes {
		switch {
		case v.EmptyDir != nil:
			p.volumes = append(p.volumes, podVolume{emptyDir: true})
		case v.PersistentVolumeClaim != nil:
			p.volumes = append(p.volumes, st.claimVolume(pod.Namespace, v.PersistentVolumeClaim.ClaimName))
		case v.Ephemeral != nil:
			p.volumes = append(p.volumes, st.claimVolume(pod.Namespace, pod.Name+"-"+v.Name))
		}
	}
	return p
}

// claimVolume is a pod's volume from a claim, with its PV when bound.
func (st *state) claimVolume(namespace, claim string) podVolume {
	v := podVolume{claim: claim}
	pvc := st.pvcs[namespace+"/"+claim]
	if pvc == nil {
		return v
	}
	v.pvc = pvc
	if pvc.Spec.StorageClassName != nil {
		v.storageClass = *pvc.Spec.StorageClassName
	}
	for _, m := range pvc.Spec.AccessModes {
		v.accessModes = append(v.accessModes, string(m))
	}
	pv := st.pvs[pvc.Spec.VolumeName]
	if pv == nil {
		return v
	}
	v.pv = pv
	switch {
	case pv.Spec.CSI != nil:
		v.driver = pv.Spec.CSI.Driver
	case pv.Spec.Local != nil:
		v.driver = "local"
	case pv.Spec.HostPath != nil:
		v.driver = "hostPath"
	case pv.Spec.NFS != nil:
		v.driver = "nfs"
	}
	if pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil {
		if sel, err := nodeaffinity.NewNodeSelector(pv.Spec.NodeAffinity.Required); err == nil {
			v.affinity = sel
		}
	}
	return v
}

// topOwner follows a pod's controller references as far as the snapshot
// knows the objects. The last object it does not know is a stub.
func (st *state) topOwner(pod *corev1.Pod) (objKey, map[string]any) {
	ref := metav1.GetControllerOf(pod)
	if ref == nil {
		return objKey{}, map[string]any{}
	}
	namespace := pod.Namespace
	key := keyOf(ref.APIVersion, ref.Kind, namespace, ref.Name)
	for range 8 {
		obj, ok := st.objects[key]
		if !ok {
			return key, map[string]any{"apiVersion": ref.APIVersion, "kind": ref.Kind,
				"metadata": map[string]any{"name": ref.Name, "namespace": namespace}}
		}
		u := unstructured.Unstructured{Object: obj}
		next := metav1.GetControllerOfNoCopy(&u)
		if next == nil {
			return key, obj
		}
		ref = next
		key = keyOf(ref.APIVersion, ref.Kind, namespace, ref.Name)
	}
	return key, st.objects[key]
}

// take puts p on node, with its requests.
func (st *state) take(p *simPod, node string) {
	p.node = node
	if node == "" || p.finished || p.gone {
		return
	}
	used := st.used[node]
	if used == nil {
		used = corev1.ResourceList{}
		st.used[node] = used
	}
	for name, q := range p.requests {
		u := used[name]
		u.Add(q)
		used[name] = u
	}
	st.podCount[node]++
}

// leave takes p off its node.
func (st *state) leave(p *simPod) {
	node := p.node
	if node == "" || p.finished || p.gone {
		return
	}
	used := st.used[node]
	for name, q := range p.requests {
		u := used[name]
		u.Sub(q)
		if u.Sign() < 0 {
			u = resource.Quantity{}
		}
		used[name] = u
	}
	st.podCount[node]--
}

// move puts p on node for the rest of the hop.
func (st *state) move(p *simPod, node string) {
	st.leave(p)
	p.moved = p.moved || node != p.node
	st.take(p, node)
	p.json = nil
}

// onNode are the pods on node, in the snapshot's order.
func (st *state) onNode(node string) []*simPod {
	var out []*simPod
	for _, p := range st.pods {
		if p.node == node && !p.gone {
			out = append(out, p)
		}
	}
	return out
}

// sameOwner are the pods, not finished or gone, of owner.
func (st *state) sameOwner(owner objKey) []*simPod {
	var out []*simPod
	for _, p := range st.pods {
		if p.owner == owner && !p.finished && !p.gone {
			out = append(out, p)
		}
	}
	return out
}

// budgetsOf are the budgets that select p.
func (st *state) budgetsOf(p *simPod) []*budget {
	var out []*budget
	for _, b := range st.budgets {
		if b.selects(p) {
			out = append(out, b)
		}
	}
	return out
}
