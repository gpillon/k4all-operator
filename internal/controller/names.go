package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// The labels the operator puts on what it makes.
const (
	// managedByLabel, with managedByK4all, marks what the operator makes.
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByK4all = "k4all-operator"
	// labelTrue is the value of a label that only marks.
	labelTrue = "true"
	// runnerNodeLabel on a runner pod names its node, as a label value
	// (shortName): the node is the pod's nodeName.
	runnerNodeLabel = "network.k4all.magesgate.com/node"
)

// nameMax is the length of a label value, and of the pod names the
// operator makes.
const nameMax = 63

// nodeNamePattern is a Kubernetes node name.
var nodeNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// hashHex is the first n hexadecimal characters of data's sha256: a short
// name of it.
func hashHex(data []byte, n int) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:n]
}

// shortName is name when it fits a label value and a pod name (63
// characters), else its first characters, a dash and 8 characters of its
// hash. The cut drops the dots and the dashes it ends on: the result is
// still a DNS name and a label value.
func shortName(name string) string {
	if len(name) <= nameMax {
		return name
	}
	return strings.TrimRight(name[:nameMax-9], ".-") + "-" + hashHex([]byte(name), 8)
}
