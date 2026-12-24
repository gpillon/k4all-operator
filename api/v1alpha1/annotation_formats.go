/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utiljson "k8s.io/apimachinery/pkg/util/json"
)

// NodeCNISwitchAnnotation is on every Node while a CNI switch is in work.
// The operator writes it on every Node before it removes anything of the old
// CNI, and removes it from every Node as the last act of the switch; a
// switch that stalls keeps it. Readers (the ClusterUpgrade, the
// node-settings rollout, the network rollout, k4all-upgrade on the nodes)
// test its presence with a non-empty value on any Node, and never parse the
// value.
const NodeCNISwitchAnnotation = "k4all.magesgate.com/cni-switch"

// The JSON values of two annotations of the upgrade readiness. They are no
// part of a CRD: other programs read them (k4all-upgrade reads
// drain-readiness), so their formats are API like the CRDs. A field is never
// renamed; a new field is optional and readers ignore fields they do not know.

const (
	// DrainReadinessFormat is the format version DrainReadiness.Encode writes
	// and DecodeDrainReadiness reads.
	DrainReadinessFormat = 1
	// DrainReadinessMaxBytes is the most the drain-readiness value takes.
	DrainReadinessMaxBytes = 2048
	// DrainReadinessMaxMessages is the most messages of DrainReadiness.First.
	DrainReadinessMaxMessages = 3
)

// DrainReadiness is the value of the Node annotation
// k4all.magesgate.com/drain-readiness: the node's part of the readiness
// report, for k4all-upgrade on that node. For example:
//
//	{"v":1,"at":"2026-11-24T01:12:25Z","release":"v2.8.0","blocks":1,"disrupts":12,
//	 "first":["CNPGSingleInstance db/app-pg: PDB app-pg-primary allows no disruption"]}
//
// +kubebuilder:object:generate=false
type DrainReadiness struct {
	// Format version: DrainReadinessFormat.
	V int `json:"v"`
	// When the check ran (RFC 3339, UTC).
	At metav1.Time `json:"at"`
	// The report's release.
	Release string `json:"release"`
	// Blocks findings of this node, plus the cluster's Blocks findings
	// (Ceph not healthy holds every node).
	Blocks int32 `json:"blocks"`
	// Disrupts findings of this node.
	Disrupts int32 `json:"disrupts"`
	// At most DrainReadinessMaxMessages messages, Blocks first, each a
	// DrainReadinessLine. Always present, empty when there is nothing to say.
	First []string `json:"first"`
}

// DrainReadinessLine is a finding as an entry of DrainReadiness.First:
// "<Kind> <namespace>/<name>: <message>", or "<Kind> <name>: <message>" for a
// cluster-scoped object.
func DrainReadinessLine(f Finding) string {
	line := f.Kind + " " + f.Object.Name
	if f.Object.Namespace != "" {
		line = f.Kind + " " + f.Object.Namespace + "/" + f.Object.Name
	}
	if f.Message != "" {
		line += ": " + f.Message
	}
	return line
}

// ellipsis ends a message Encode shortened.
const ellipsis = "…"

// Encode returns d as the annotation value, in format version 1, with at
// most DrainReadinessMaxMessages messages and at most DrainReadinessMaxBytes
// bytes. When the messages do not fit, each gets an even share of the room
// (a shorter one stays whole and leaves its rest to the others), and a
// message longer than its share is cut at a rune boundary and ends with "…".
// It fails when d.At is not set, or when the value does not fit even with
// every message empty.
func (d DrainReadiness) Encode() (string, error) {
	if d.At.IsZero() {
		return "", errors.New(NodeDrainReadinessAnnotation + ": at is not set")
	}
	d.V = DrainReadinessFormat
	first := d.First
	if len(first) > DrainReadinessMaxMessages {
		first = first[:DrainReadinessMaxMessages]
	}
	d.First = append(make([]string, 0, len(first)), first...)

	empty := d
	empty.First = make([]string, len(d.First))
	frame, err := marshalCompact(empty)
	if err != nil {
		return "", fmt.Errorf("%s: %w", NodeDrainReadinessAnnotation, err)
	}
	room := DrainReadinessMaxBytes - len(frame)
	if room < 0 {
		return "", fmt.Errorf("%s: %d bytes with every message empty, more than %d",
			NodeDrainReadinessAnnotation, len(frame), DrainReadinessMaxBytes)
	}
	costs := make([]int, len(d.First))
	for i, m := range d.First {
		costs[i] = jsonLen(m)
	}
	share := fairShare(costs, room)
	for i, m := range d.First {
		if costs[i] > share {
			d.First[i] = cut(m, share)
		}
	}
	value, err := marshalCompact(d)
	if err != nil {
		return "", fmt.Errorf("%s: %w", NodeDrainReadinessAnnotation, err)
	}
	if len(value) > DrainReadinessMaxBytes { // jsonCost never counts low
		return "", fmt.Errorf("%s: %d bytes, more than %d", NodeDrainReadinessAnnotation, len(value), DrainReadinessMaxBytes)
	}
	return string(value), nil
}

// fairShare is the most each message may take so that all of them take at
// most room bytes, a message that takes less than its share staying whole:
// the largest share with the sum of min(cost, share) within room.
func fairShare(costs []int, room int) int {
	sorted := slices.Sorted(slices.Values(costs))
	for i, c := range sorted {
		share := room / (len(sorted) - i)
		if c > share {
			return share
		}
		room -= c
	}
	return math.MaxInt
}

// cut returns the longest start of m that, with the ellipsis, takes at most
// room bytes in JSON, ending at a rune boundary; empty when nothing of m fits.
func cut(m string, room int) string {
	room -= len(ellipsis)
	n, end := 0, 0
	for end < len(m) {
		r, size := utf8.DecodeRuneInString(m[end:])
		if n+jsonCost(r, size) > room {
			break
		}
		n += jsonCost(r, size)
		end += size
	}
	if end == 0 {
		return ""
	}
	return m[:end] + ellipsis
}

// jsonLen is the bytes s takes inside a JSON string (marshalCompact).
func jsonLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		n += jsonCost(r, size)
		i += size
	}
	return n
}

// jsonCost is the bytes a rune of size bytes takes inside a JSON string, as
// encoding/json writes it without HTML escapes; never less (control
// characters other than \n, \r, \t count as \u00XX).
func jsonCost(r rune, size int) int {
	switch {
	case r == utf8.RuneError && size == 1:
		return len(`\ufffd`) // invalid UTF-8
	case r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t':
		return 2
	case r < 0x20 || r == '\u2028' || r == '\u2029':
		return len(`\u00XX`)
	}
	return size
}

// DecodeDrainReadiness reads a drain-readiness value. It refuses a format
// version other than DrainReadinessFormat.
func DecodeDrainReadiness(value string) (DrainReadiness, error) {
	var d DrainReadiness
	if err := json.Unmarshal([]byte(value), &d); err != nil {
		return DrainReadiness{}, fmt.Errorf("%s: %w", NodeDrainReadinessAnnotation, err)
	}
	if d.V != DrainReadinessFormat {
		return DrainReadiness{}, fmt.Errorf("%s: format version %d, want %d",
			NodeDrainReadinessAnnotation, d.V, DrainReadinessFormat)
	}
	return d, nil
}

// RemediationRecordFormat is the format version EncodeRemediationRecords
// writes and DecodeRemediationRecords reads.
const RemediationRecordFormat = 1

// RemediationRecord is one entry of the annotation
// k4all.magesgate.com/remediations on an object k4all changed for a drain:
// the durable copy of the remediation record. The annotation is a JSON list,
// since one object may carry records of several nodes or hops. For example:
//
//	[{"v":1,"id":"rm-4c1f9a","remediation":"cnpg-maintenance-window","node":"worker-1",
//	  "hop":"v2.8.0","at":"2026-11-24T01:20:00Z","by":"approval",
//	  "saved":{"spec":{"nodeMaintenanceWindow":{"inProgress":false,"reusePVC":true}}},
//	  "set":{"spec":{"nodeMaintenanceWindow":{"inProgress":true,"reusePVC":true}}}}]
//
// +kubebuilder:object:generate=false
type RemediationRecord struct {
	// Format version: RemediationRecordFormat.
	V int `json:"v"`
	// The record id, as in RemediationRecordStatus.
	ID string `json:"id"`
	// The remediation's id in the catalog.
	Remediation string `json:"remediation"`
	// The node whose drain it was applied for.
	Node string `json:"node"`
	// The hop it was applied for.
	Hop string `json:"hop"`
	// When k4all applied it.
	At metav1.Time `json:"at"`
	// What made k4all apply it: approval or auto. Optional, added in format
	// version 1 by operator v0.7.0's remediations: a record without it reads
	// as approval when an Apply approval for it exists, else as auto.
	By RemediationTrigger `json:"by,omitempty"`
	// What the fields of Set were before, as a part of the object
	// ({"spec": {...}}). A leaf of Set that Saved lacks was absent: the
	// restore removes it. Numbers are int64 or float64, as in an
	// unstructured object.
	Saved map[string]interface{} `json:"saved"`
	// What k4all wrote, as a part of the object.
	Set map[string]interface{} `json:"set"`
}

// EncodeRemediationRecords returns records as the annotation value, each in
// format version 1. Saved and Set are written as {} when nil.
func EncodeRemediationRecords(records []RemediationRecord) (string, error) {
	out := make([]RemediationRecord, len(records))
	for i, r := range records {
		r.V = RemediationRecordFormat
		if r.Saved == nil {
			r.Saved = map[string]interface{}{}
		}
		if r.Set == nil {
			r.Set = map[string]interface{}{}
		}
		out[i] = r
	}
	value, err := marshalCompact(out)
	if err != nil {
		return "", fmt.Errorf("%s: %w", RemediationsAnnotation, err)
	}
	return string(value), nil
}

// DecodeRemediationRecords reads a remediations value. Numbers in Saved and
// Set come back as int64 where they are integers. It refuses a record of a
// format version other than RemediationRecordFormat: the operator never
// restores what it cannot read.
func DecodeRemediationRecords(value string) ([]RemediationRecord, error) {
	var records []RemediationRecord
	if err := utiljson.Unmarshal([]byte(value), &records); err != nil {
		return nil, fmt.Errorf("%s: %w", RemediationsAnnotation, err)
	}
	for _, r := range records {
		if r.V != RemediationRecordFormat {
			return nil, fmt.Errorf("%s: record %q has format version %d, want %d",
				RemediationsAnnotation, r.ID, r.V, RemediationRecordFormat)
		}
	}
	return records, nil
}

// marshalCompact is v as JSON, without HTML escapes ("->" stays "->").
func marshalCompact(v interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
