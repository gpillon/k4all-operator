// Package shipped holds the graph readers of the operators already
// published, byte for byte: v0_5/graph.go is internal/upgradegraph/graph.go
// of v0.4.0 to v0.5.8, v0_7/graph.go the one of v0.6.0 to v0.7.5 (the file
// has no other version since it exists). Only the tests of upgradegraph
// import them: they prove that a graph with "clusterPatches" (k4all v2.8.0,
// k4all#300) gives a published operator the answers it gives without the
// list. Never edit the copies: the test checks their git blob ids.
package shipped
