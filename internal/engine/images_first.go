package engine

import (
	"cmp"
	"context"
	goerrors "errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The images of a component are on the nodes before its pods restart
// (gpillon/k4all-operator#226). A DaemonSet without maxSurge stops its pod on
// a node first, and the node then downloads the new image: for that time the
// node has no Cilium agent, no Envoy, no ingress. So before an apply:
//
//   - the objects that it is about to write say which DaemonSets get which new
//     images, and the pods that run now say on which nodes (NewDaemonSetImages);
//   - on one node after the other a pod names the images (ImageLoader). The
//     kubelet of the node loads them, with the node's own registries, mirrors
//     and proxy, exactly as it would for the component's own pod;
//   - nothing of an image is run: the command of the pod's containers is a
//     file that is in no image, so a container is made and cannot start. That
//     the kubelet tried is the sign that it has the image, and it needs no
//     shell in it. The pod is deleted then.
//
// One node at a time, because the unpacking of a big image on a control plane
// can stop etcd's writes (gpillon/k4all#401): two members of etcd never have
// that together, and it is over before a pod restarts. The end of a load is
// read from the API server, so etcd has written it before the next node begins.

// PodImages are new images for pods that run now and are about to restart.
type PodImages struct {
	// Namespace is the one of the pods: what loads the images is in it too,
	// where the PullSecrets are, and where the node's network
	// (HostNetwork) is allowed to it as it is to them.
	Namespace   string
	HostNetwork bool
	PullSecrets []corev1.LocalObjectReference
	Images      []string
	// Nodes are those with such a pod that is ready. On another one nothing
	// is lost while the image is downloaded.
	Nodes []string
}

// BeforeApply calls f with the objects that an apply is about to write, those
// of a Helm component as Helm renders them, and the component as it is applied,
// its version resolved. An error of f stops the apply: nothing is written but
// the CRDs of a chart (applyCRDs), which are there before f is asked. f is
// not called for a Helm release that is not installed yet, nor when the objects
// cannot be read: the apply itself says that then.
func BeforeApply(f LookAhead) ReconcileOption {
	return func(o *reconcileOptions) { o.beforeApply = f }
}

// LookAhead is told what an apply is about to write (BeforeApply).
type LookAhead func(ctx context.Context, spec k4allv1alpha1.ComponentSpec, objects []unstructured.Unstructured) error

// NewDaemonSetImages are the images that the DaemonSets among objects are
// about to get, and that their pods do not run now. Not of a DaemonSet that is
// not in the cluster, and not of one that starts its new pod first (maxSurge)
// or replaces none by itself (OnDelete).
func NewDaemonSetImages(
	ctx context.Context, c client.Reader, objects []unstructured.Unstructured, defaultNamespace string,
) ([]PodImages, error) {
	var out []PodImages
	for i := range objects {
		if !isWorkload(&objects[i]) || objects[i].GetKind() != daemonSetKind {
			continue
		}
		next, now := &appsv1.DaemonSet{}, &appsv1.DaemonSet{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(objects[i].Object, next); err != nil {
			return nil, fmt.Errorf("daemonset %s: %w", objects[i].GetName(), err)
		}
		if !stopsItsPodFirst(next) {
			continue
		}
		key := client.ObjectKey{Namespace: cmp.Or(next.Namespace, defaultNamespace), Name: next.Name}
		if err := c.Get(ctx, key, now); errors.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("daemonset %s: %w", key, err)
		}
		have := imagesOf(&now.Spec.Template.Spec)
		images := slices.DeleteFunc(imagesOf(&next.Spec.Template.Spec), func(image string) bool { return slices.Contains(have, image) })
		selector, err := metav1.LabelSelectorAsSelector(now.Spec.Selector)
		if len(images) == 0 || err != nil || selector.Empty() {
			continue
		}
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return nil, fmt.Errorf("the pods of daemonset %s: %w", key, err)
		}
		out = append(out, PodImages{
			Namespace: key.Namespace, HostNetwork: next.Spec.Template.Spec.HostNetwork,
			PullSecrets: next.Spec.Template.Spec.ImagePullSecrets, Images: images,
			Nodes: NodesOfReadyPods(pods.Items, func(pod *corev1.Pod) bool { return metav1.IsControlledBy(pod, now) }),
		})
	}
	return out, nil
}

// NodesOfReadyPods names the nodes of the pods that are ready and that match
// accepts.
func NodesOfReadyPods(pods []corev1.Pod, match func(*corev1.Pod) bool) []string {
	var nodes []string
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp == nil && podReady(pod) && match(pod) && !slices.Contains(nodes, pod.Spec.NodeName) {
			nodes = append(nodes, pod.Spec.NodeName)
		}
	}
	return nodes
}

// stopsItsPodFirst tells whether a rollout of d stops the pod on a node before
// it starts the new one there.
func stopsItsPodFirst(d *appsv1.DaemonSet) bool {
	if d.Spec.UpdateStrategy.Type == appsv1.OnDeleteDaemonSetStrategyType {
		return false
	}
	ru := d.Spec.UpdateStrategy.RollingUpdate
	return ru == nil || ru.MaxSurge == nil || ru.MaxSurge.String() == "0" || ru.MaxSurge.String() == "0%"
}

// imagesOf are the images of a pod's containers, each once.
func imagesOf(pod *corev1.PodSpec) []string {
	var images []string
	for _, containers := range [][]corev1.Container{pod.InitContainers, pod.Containers} {
		for _, c := range containers {
			if c.Image != "" && !slices.Contains(images, c.Image) {
				images = append(images, c.Image)
			}
		}
	}
	return images
}

const (
	// loadsImagesLabel is on every pod that loads images, with the component's
	// name: what an operator that was killed left is found by it.
	loadsImagesLabel = "k4all.magesgate.com/loads-images"
	// noCommand is in no image.
	noCommand = "/k4all-only-loads-this-image"
	// loadLook is the time between two looks at the pod.
	loadLook = 2 * time.Second
	// loadStartWait is how long a node may take to begin, and how long the
	// kubelet may try an image that it cannot get.
	loadStartWait = time.Minute
	// loadRequestWait bounds one request: an API server that waits for etcd
	// is asked again.
	loadRequestWait = 10 * time.Second
	// loadDeadline ends a pod that no operator comes back for.
	loadDeadline = 20 * time.Minute
	// loadsMayFail is after how many nodes that failed the others are not
	// tried: a registry that does not answer is the same for all.
	loadsMayFail = 2
)

// ImageLoader makes the nodes load images before the pods that need them
// restart.
type ImageLoader struct {
	Client    client.Client
	Reader    client.Reader // reads the API server, not a cache
	Component string
	Owner     *metav1.OwnerReference
	Every     time.Duration // between two looks, loadLook when 0
	// GoOn is asked at every look: an error ends the work, and is what Load
	// returns.
	GoOn func(ctx context.Context) error
	// Says is told what the work is on now.
	Says func(ctx context.Context, what string)
}

// imageLoad is the work on one node.
type imageLoad struct {
	node         string
	controlPlane bool
	PodImages
}

// Load loads the images on their nodes, one node after the other, the control
// planes first: when the time ends before the last node, those with etcd have
// had it. A node that has the images already costs nothing. It ends after
// limit. on are the nodes that loaded, and left says of the others why they
// did not, "" when there is none. An error is only one of GoOn, or that ctx is
// over; a load that failed is none.
func (l *ImageLoader) Load(ctx context.Context, all []PodImages, limit time.Duration) (on []string, left string, err error) {
	until := time.Now().Add(limit)
	loads, not, err := l.loads(ctx, all)
	if err != nil {
		return nil, "the nodes cannot be read: " + err.Error(), ctx.Err()
	}
	failed := 0
	for i, load := range loads {
		if failed >= loadsMayFail || !time.Now().Before(until) {
			var rest []string
			for _, other := range loads[i:] {
				rest = append(rest, other.node)
			}
			not = append(not, "not tried: "+someNames(rest))
			break
		}
		l.Says(ctx, fmt.Sprintf("loads its images on node %s first (%d of %d), its pods still run", load.node, i+1, len(loads)))
		why, err := l.loadOn(ctx, load, until)
		switch {
		case err != nil:
			return on, "", err
		case why != "":
			failed++
			not = append(not, load.node+": "+why)
		case !slices.Contains(on, load.node):
			on = append(on, load.node)
		}
	}
	return on, strings.Join(not, "; "), nil
}

// loads is the work on each node, in its order. not says which nodes are left
// out although they are up: one that is short of disk refuses the pod, and
// more images make it worse.
func (l *ImageLoader) loads(ctx context.Context, all []PodImages) (loads []imageLoad, not []string, err error) {
	nodes := &corev1.NodeList{}
	if err := l.Reader.List(ctx, nodes); err != nil {
		return nil, nil, err
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !nodeSays(node, corev1.NodeReady) {
			continue
		}
		_, controlPlane := node.Labels["node-role.kubernetes.io/control-plane"]
		had := len(loads)
		for _, images := range all {
			if !slices.Contains(images.Nodes, node.Name) {
				continue
			}
			at := had + slices.IndexFunc(loads[had:], func(o imageLoad) bool { return o.Namespace == images.Namespace })
			if at < had {
				at = len(loads)
				loads = append(loads, imageLoad{node: node.Name, controlPlane: controlPlane, PodImages: PodImages{Namespace: images.Namespace}})
			}
			load := &loads[at]
			load.HostNetwork = load.HostNetwork || images.HostNetwork
			load.PullSecrets = slices.Concat(load.PullSecrets, images.PullSecrets)
			for _, image := range images.Images {
				if !nodeHasImage(node, image) && !slices.Contains(load.Images, image) {
					load.Images = append(load.Images, image)
				}
			}
		}
		loads = slices.DeleteFunc(loads, func(o imageLoad) bool { return len(o.Images) == 0 })
		if len(loads) > had && nodeSays(node, corev1.NodeDiskPressure) {
			loads = loads[:had]
			not = append(not, node.Name+": its disk is nearly full")
		}
	}
	slices.SortStableFunc(loads, func(a, b imageLoad) int {
		if a.controlPlane != b.controlPlane {
			if a.controlPlane {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(a.node, b.node), cmp.Compare(a.Namespace, b.Namespace))
	})
	return loads, not, nil
}

func nodeSays(node *corev1.Node, condition corev1.NodeConditionType) bool {
	return slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == condition && c.Status == corev1.ConditionTrue
	})
}

// nodeHasImage tells whether the kubelet reports the image. It reports the
// biggest ones only: a pod for one that it does not name ends at once.
func nodeHasImage(node *corev1.Node, image string) bool {
	want := storedImage(image)
	return slices.ContainsFunc(node.Status.Images, func(has corev1.ContainerImage) bool {
		return slices.ContainsFunc(has.Names, func(name string) bool { return storedImage(name) == want })
	})
}

// storedImage is the name that a node keeps an image under: with its registry,
// and by the digest alone when it has one.
func storedImage(image string) string {
	name, digest, byDigest := strings.Cut(image, "@")
	path := name[strings.LastIndex(name, "/")+1:]
	if repository, tag, tagged := strings.Cut(path, ":"); tagged && byDigest {
		name = strings.TrimSuffix(name, path) + repository
	} else if !byDigest {
		name = strings.TrimSuffix(name, path) + repository + ":" + cmp.Or(tag, "latest")
	}
	host, _, hasHost := strings.Cut(name, "/")
	switch {
	case !hasHost:
		name = "docker.io/library/" + name
	case !strings.ContainsAny(host, ".:") && host != "localhost":
		name = "docker.io/" + name
	}
	if byDigest {
		return name + "@" + digest
	}
	return name
}

// loadOn makes one node load its images. why says why it did not. When the
// operator stops, the pod stays and the node goes on: the operator that comes
// next takes it over, or deletes it (RemoveImageLoads). The pause of etcd that a
// big image can make costs the operator its lease, and the load must not begin
// anew for it.
func (l *ImageLoader) loadOn(ctx context.Context, load imageLoad, until time.Time) (why string, err error) {
	pod := l.pod(load)
	key := client.ObjectKeyFromObject(pod)
	// Before the answer: a request that ran out of time may have made it.
	defer func() {
		if ctx.Err() == nil {
			_ = l.remove(ctx, l.pod(load)) // RemoveImageLoads tries again
		}
	}()
	create := func(ctx context.Context) error { return l.Client.Create(ctx, pod) }
	err = l.request(ctx, create)
	if errors.IsAlreadyExists(err) {
		err = l.request(ctx, func(ctx context.Context) error { return l.Reader.Get(ctx, key, pod) })
		if err == nil && pod.Status.Phase == corev1.PodFailed {
			if err = l.remove(ctx, pod); err == nil {
				pod = l.pod(load)
				err = l.request(ctx, create)
			}
		}
	}
	if err != nil {
		return "it gets no pod for them: " + cutMessage(err.Error(), 300), ctx.Err()
	}
	began := time.Now()
	why = "nothing is known of its pod"
	for {
		if err := l.GoOn(ctx); err != nil {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(cmp.Or(l.Every, loadLook)):
		}
		err := l.request(ctx, func(ctx context.Context) error { return l.Reader.Get(ctx, key, pod) })
		if errors.IsNotFound(err) {
			return "its pod for them was deleted", nil
		}
		if err == nil {
			done, stuck, waits := imagesLoaded(pod)
			switch {
			case done:
				return "", nil
			case stuck && (pod.Status.Phase == corev1.PodFailed || time.Since(began) >= loadStartWait):
				return waits, nil
			}
			why = waits
		}
		if !time.Now().Before(until) {
			return "not in time: " + why, nil
		}
	}
}

func (l *ImageLoader) request(ctx context.Context, do func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, loadRequestWait)
	defer cancel()
	return do(ctx)
}

func (l *ImageLoader) remove(ctx context.Context, pod *corev1.Pod) error {
	return l.request(ctx, func(ctx context.Context) error {
		return client.IgnoreNotFound(l.Client.Delete(ctx, pod, client.GracePeriodSeconds(0)))
	})
}

// RemoveImageLoads deletes the pods that load images, for when nobody waits for
// one any more: an operator that stopped left them, or one could not be deleted.
func RemoveImageLoads(ctx context.Context, c client.Client, reader client.Reader) error {
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.HasLabels{loadsImagesLabel}); err != nil {
		return err
	}
	var failed []error
	for i := range pods.Items {
		failed = append(failed, client.IgnoreNotFound(c.Delete(ctx, &pods.Items[i], client.GracePeriodSeconds(0))))
	}
	return goerrors.Join(failed...)
}

// pod is the pod that makes a node load images. It goes past the scheduler, as
// a cordoned node gets the component's new pod too. It has an owner, so a drain
// does not take it for one that nobody makes again.
func (l *ImageLoader) pod(load imageLoad) *corev1.Pod {
	// The same work has the same name, whichever operator does it.
	work := fnv.New32a()
	_, _ = fmt.Fprint(work, load.node, load.Images)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: load.Namespace, Name: fmt.Sprintf("load-images-%s-%08x", l.Component, work.Sum32()),
			Labels: map[string]string{loadsImagesLabel: l.Component, "app.kubernetes.io/managed-by": "k4all-operator"},
		},
		Spec: corev1.PodSpec{
			NodeName: load.node, HostNetwork: load.HostNetwork, ImagePullSecrets: load.PullSecrets,
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			TerminationGracePeriodSeconds: ptr.To(int64(0)),
			ActiveDeadlineSeconds:         ptr.To(int64(loadDeadline.Seconds())),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65534)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
		},
	}
	if l.Owner != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*l.Owner}
	}
	for i, image := range load.Images {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name: fmt.Sprintf("image-%d", i), Image: image, ImagePullPolicy: corev1.PullIfNotPresent,
			Command: []string{noCommand},
			SecurityContext: &corev1.SecurityContext{
				AllowPrivilegeEscalation: ptr.To(false),
				Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			},
		})
	}
	return pod
}

// imagesLoaded tells whether the kubelet has every image of the pod. The
// kubelet gets the image first and makes the container then, so whatever it
// says of a container but that it waits for that, it has the image. When it
// has not, waits says what is missing, and stuck that it is no download that
// goes on.
func imagesLoaded(pod *corev1.Pod) (done, stuck bool, waits string) {
	if pod.Status.StartTime == nil {
		return false, true, cmp.Or(cutMessage(strings.TrimSpace(pod.Status.Reason+" "+pod.Status.Message), 200),
			"its kubelet did not take the pod for them")
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReadyToStartContainers && cond.Status == corev1.ConditionFalse {
			stuck, waits = true, "the pod for them got no network"
		}
	}
	loaded := 0
	for _, cs := range pod.Status.ContainerStatuses {
		w := cs.State.Waiting
		switch {
		case cs.State.Running != nil || cs.State.Terminated != nil:
			loaded++
		case w == nil || w.Reason == "" || w.Reason == "ContainerCreating" || w.Reason == "PodInitializing":
			waits = cmp.Or(waits, "still loading "+cs.Image)
		case imageReasons[w.Reason]:
			return false, true, cutMessage(fmt.Sprintf("%s (image %s): %s", w.Reason, cs.Image, w.Message), 200)
		default:
			loaded++
		}
	}
	if loaded == len(pod.Spec.Containers) {
		return true, false, ""
	}
	if pod.Status.Phase == corev1.PodFailed {
		return false, true, cutMessage(strings.TrimSpace("the pod for them failed: "+pod.Status.Reason+" "+pod.Status.Message), 200)
	}
	return false, stuck, cmp.Or(waits, "its images are not loaded yet")
}
