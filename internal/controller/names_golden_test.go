package controller

import "testing"

// The names and hashes below are kept on the nodes and in the cluster
// (NNCP annotations, interface names, pod names): a change to one rewrites
// every node's NNCP at upgrade, or makes interfaces again. They must not
// move.
func TestPersistedNamesAndHashesDoNotMove(t *testing.T) {
	cases := []struct{ name, got, want string }{
		{"node intent", nodeIntent{Bridges: []bridgeIntent{{Name: "brlab", Port: "ens19", MTU: 9000}},
			Ports: []portIntent{{Name: "stor7", Bridge: "brlab", VLAN: 7, Address: "192.168.77.10/24"}}}.hash(), "2ee854e19d2dcb63"},
		{"empty node intent", nodeIntent{}.hash(), "44136fa355b3678a"},
		{"firewall", firewallHash([]firewallEntry{{ports: "80", protocol: "tcp"},
			{ports: "6789-6790", protocol: "tcp", source: "192.168.7.0/24"}}), "224a63231a4c60d6"},
		{"long interface", shortInterfaceName("storage-replication"), "storage-r-d0b42"},
		{"short interface", shortInterfaceName("stor7"), "stor7"},
		{"interface cut at a dot", shortInterfaceName("a-very-long.name"), "a-very-lo-d6400"},
		{"test interface", networkTestInterface("6f1c2a52-8a0e-4f43-9d2b-0c3a4e5f6a7b"), "k4t53720b8e"},
		{"long pod name", shortName("k4all-firewall-node-with-a-rather-long-name.k4all-lab.example.internal", 63),
			"k4all-firewall-node-with-a-rather-long-name.k4all-lab-0e68b272"},
		{"short pod name", shortName("k4all-firewall-n1", 63), "k4all-firewall-n1"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: %q, want %q", c.name, c.got, c.want)
		}
	}
}
