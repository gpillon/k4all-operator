package nodesettings

import (
	"fmt"
	"slices"
	"strings"

	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

// Load is what pods take of their node, as kubelet counts them when it
// starts: every pod that is not finished, the static ones too.
type Load struct {
	Pods int64
	// CPU (millicores) and Memory (bytes) are the pods' requests.
	CPU    int64
	Memory int64
	// Hugepages is what they request (bytes) of each page size.
	Hugepages map[string]int64
}

// Room is what a node has for its pods now: its allocatable. A 0 is not
// reported yet.
type Room struct {
	Pods   int64
	CPU    int64 // millicores
	Memory int64 // bytes, without the hugepages
	// Hugepages is what is reserved (bytes) of each page size.
	Hugepages map[string]int64
}

// spareSlots is how far maxPods stays above the pods of a node: an update
// starts new pods beside the old ones, and one of them can be the operator,
// which alone can set maxPods back.
const spareSlots = 10

// defaultMaxPods is kubelet's own, for a KubeletConfiguration without maxPods.
const defaultMaxPods = 110

// noRoom says which pods would not fit the desired settings, "" when all do.
// A kubelet that starts admits the pods of its node again, and fails for
// good what does not fit (OutOfpods, OutOfcpu, OutOfmemory): with a maxPods
// that is too low the operator too, and then nothing sets it back
// (k4all-operator#245).
//
// Only a node that still lacks the settings is checked, one that has them is
// full at worst, and only for what it would have less of than now. The pods
// that count are those that are there when its kubelet starts: all of them,
// or what a drain leaves, where one comes first. So the pods that the
// rollout itself moves to the next node never stop it halfway.
func (d *decision) noRoom() string {
	write, err := d.configWrite()
	if err != nil {
		return "" // run says so
	}
	doc := d.in.KubeletConfig
	if write != nil && write.KubeletConfig != "" {
		doc = write.KubeletConfig
	}
	var kubelet struct {
		MaxPods            int64  `yaml:"maxPods"`
		ReservedSystemCPUs string `yaml:"reservedSystemCPUs"`
	}
	if err := yaml.Unmarshal([]byte(doc), &kubelet); err != nil {
		return ""
	}
	if kubelet.MaxPods == 0 {
		kubelet.MaxPods = defaultMaxPods
	}
	var slots, requests string
	var most int64
	for _, n := range d.nodes {
		if !Pending(n, d.desired) {
			continue
		}
		load, pods := n.Load, "the pods of node "+n.Name
		if len(d.nodes) > 1 && d.classOf(n).Drains() {
			load, pods = n.Stays, "the static and DaemonSet pods of node "+n.Name
			if n.Keeps {
				pods = "the pods that a drain leaves on node " + n.Name
			}
		}
		if (n.Room.Pods == 0 || kubelet.MaxPods < n.Room.Pods) && load.Pods+spareSlots > kubelet.MaxPods && load.Pods > most {
			most = load.Pods
			slots = fmt.Sprintf("maxPods %d%s: %s are %d. kubelet stops those above the limit, and an update starts "+
				"new pods beside the old ones: set at least %d, or run fewer pods there",
				kubelet.MaxPods, d.whose(), pods, load.Pods, load.Pods+spareSlots)
		}
		if requests == "" {
			requests = strings.Join(append(checkCPUs(kubelet.ReservedSystemCPUs, n, load, pods), d.checkMemory(n, load, pods)...), "; ")
		}
	}
	return strings.Join(slices.DeleteFunc([]string{slots, requests}, func(s string) bool { return s == "" }), "; ")
}

// whose tells of a maxPods that the ClusterConfig does not have where it
// comes from.
func (d *decision) whose() string {
	if d.desired.Kubelet.MaxPods != nil {
		return ""
	}
	return " (the value without spec.nodes.kubelet.maxPods)"
}

func checkCPUs(reserved string, n Node, load Load, pods string) []string {
	set, err := ParseCPUSet(reserved)
	if err != nil || n.CPUs <= 0 {
		return nil // none reserved, or not reported yet
	}
	left := n.CPUs - int64(len(set))
	if n.Room.CPU > 0 && left*1000 >= n.Room.CPU || load.CPU <= left*1000 {
		return nil
	}
	wayOut := "run fewer pods there"
	if most := n.CPUs - (load.CPU+999)/1000; most > 0 {
		wayOut = fmt.Sprintf("reserve at most %d, or %s", most, wayOut)
	}
	return []string{fmt.Sprintf("reservedSystemCPUs %s leaves %d CPUs to %s, and they request %dm. kubelet stops those that do not fit: %s",
		reserved, left, pods, load.CPU, wayOut)}
}

// checkMemory checks the hugepages of the page sizes that k4all has or gets:
// one set by hand is not k4all's, and stays.
func (d *decision) checkMemory(n Node, load Load, pods string) []string {
	var problems []string
	var more, have int64
	has, _ := d.has(n)
	had := has.Hugepages
	for _, size := range []string{"1Gi", "2Mi"} {
		if d.desired.Hugepages[size] == had[size] {
			continue // the kernel may have reserved fewer than asked for: that stays too
		}
		want, now := pageBytes[size]*int64(d.desired.Hugepages[size]), n.Room.Hugepages[size]
		more, have = more+want-now, have+now
		if used := load.Hugepages[size]; want < now && used > want {
			problems = append(problems, fmt.Sprintf("hugepages %s: %s request %d, more than %d. kubelet stops those that do not fit: "+
				"set at least %d, or run fewer pods there", size, pods, used/pageBytes[size], d.desired.Hugepages[size], used/pageBytes[size]))
		}
	}
	if left := n.Room.Memory - more; more > 0 && n.Room.Memory > 0 && load.Memory > left {
		problems = append(problems, fmt.Sprintf("the hugepages leave %dMi of memory to %s, and they request %dMi. "+
			"kubelet stops those that do not fit: set at most %dMi of hugepages, or run fewer pods there",
			max(left, 0)>>20, pods, load.Memory>>20, max(have+n.Room.Memory-load.Memory, 0)>>20))
	}
	return problems
}

// Pending tells whether n runs an agent that applies node settings and still
// lacks s: only then do its Load and Stays matter.
func Pending(n Node, s Settings) bool {
	ok, _ := eligible(n)
	return ok && applied(n) != s.Hash()
}

// unfit says why the desired settings do not fit the nodes, or the pods on
// them; "" when they do.
func (d *decision) unfit() string {
	if msg := Validate(d.desired, d.in.Nodes, d.in.PodNetwork); msg != "" {
		return msg
	}
	return d.noRoom()
}
