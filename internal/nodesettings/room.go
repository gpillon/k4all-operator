package nodesettings

import (
	"fmt"
	"sort"
	"strings"

	yaml "sigs.k8s.io/yaml/goyaml.v3"
)

// Load is what the pods of a node take of it: all but the finished ones, as
// kubelet counts them when it starts.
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

// checkRoom says which node's pods would not fit s, "" when all do. A
// kubelet that starts admits its pods again, and fails for good what does
// not fit (OutOfpods, OutOfcpu, OutOfmemory): with a maxPods that is too low
// the operator too, and then nothing sets it back (k4all-operator#245).
//
// kubelet is the KubeletConfiguration the nodes would get. pending are the
// nodes that still need s: one that has it is full at worst. A setting that
// takes no room from a node is not checked there.
//
// What a node loses in CPUs and memory matters only to a single one: any
// other is drained first (single: Drains only cordons it).
func checkRoom(s Settings, kubelet string, pending []Node, single bool) string {
	var fields struct {
		MaxPods            int64  `yaml:"maxPods"`
		ReservedSystemCPUs string `yaml:"reservedSystemCPUs"`
	}
	if err := yaml.Unmarshal([]byte(kubelet), &fields); err != nil {
		return "" // configWrite says so
	}
	if fields.MaxPods == 0 {
		fields.MaxPods = defaultMaxPods
	}
	var problems []string
	if p := checkSlots(fields.MaxPods, pending); p != "" {
		problems = append(problems, p)
	}
	if single && len(pending) == 1 {
		problems = append(problems, checkRequests(s, fields.ReservedSystemCPUs, pending[0])...)
	}
	return strings.Join(problems, "; ")
}

func checkSlots(maxPods int64, pending []Node) string {
	var fullest *Node
	for i := range pending {
		n := &pending[i]
		if (n.Room.Pods == 0 || maxPods < n.Room.Pods) && (fullest == nil || n.Load.Pods > fullest.Load.Pods) {
			fullest = n
		}
	}
	if fullest == nil || fullest.Load.Pods+spareSlots <= maxPods {
		return ""
	}
	return fmt.Sprintf("maxPods %d: node %s has %d pods, and kubelet stops those that do not fit: at least %d",
		maxPods, fullest.Name, fullest.Load.Pods, fullest.Load.Pods+spareSlots)
}

// checkRequests checks what the pods of n, which is not drained, request.
func checkRequests(s Settings, reserved string, n Node) []string {
	var problems []string
	if set, err := ParseCPUSet(reserved); err == nil && n.CPUs > 0 {
		left := (n.CPUs - int64(len(set))) * 1000
		if (n.Room.CPU == 0 || left < n.Room.CPU) && n.Load.CPU > left {
			problems = append(problems, fmt.Sprintf("reservedSystemCPUs %s leaves %d CPUs to the pods of node %s, and they request %.2f: "+
				"kubelet stops those that do not fit", reserved, left/1000, n.Name, float64(n.Load.CPU)/1000))
		}
	}
	var more int64
	sizes := make([]string, 0, len(pageBytes))
	for size := range pageBytes {
		sizes = append(sizes, size)
	}
	sort.Strings(sizes)
	for _, size := range sizes {
		want := pageBytes[size] * int64(s.Hugepages[size])
		more += want - n.Room.Hugepages[size]
		if used := n.Load.Hugepages[size]; want < n.Room.Hugepages[size] && used > want {
			problems = append(problems, fmt.Sprintf("hugepages %s: %d: the pods of node %s request %d, and kubelet stops those that do not fit",
				size, s.Hugepages[size], n.Name, used/pageBytes[size]))
		}
	}
	if left := n.Room.Memory - more; more > 0 && n.Room.Memory > 0 && n.Load.Memory > left {
		problems = append(problems, fmt.Sprintf("the hugepages leave %dMi of memory to the pods of node %s, and they request %dMi: "+
			"kubelet stops those that do not fit", max(left, 0)>>20, n.Name, n.Load.Memory>>20))
	}
	return problems
}

// Pending tells whether n runs an agent that applies node settings and still
// lacks s: only then does its Load matter.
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
	kubelet := d.in.KubeletConfig
	if write, err := d.configWrite(); err == nil && write != nil && write.KubeletConfig != "" {
		kubelet = write.KubeletConfig
	}
	var pending []Node
	for _, n := range d.nodes {
		if Pending(n, d.desired) {
			pending = append(pending, n)
		}
	}
	return checkRoom(d.desired, kubelet, pending, len(d.nodes) == 1)
}
