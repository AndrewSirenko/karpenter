// Package mutate builds the JSON patch that makes a pod's volume limit visible
// to Karpenter and kube-scheduler as scheduling constraints.
package mutate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	Prefix          = "csi.volume-slots"
	SpreadLabel     = Prefix + "/has-volume"
	MutatedAnnotate = Prefix + "/mutated"
	HostnameKey     = corev1.LabelHostname
)

type Op struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// SlotLabelKey is the pod label key for slot c.
func SlotLabelKey(c int) string { return Prefix + "/" + strconv.Itoa(c) }

// LabelValue returns id if it is a valid label value, else "h" + 40 hex chars of
// its SHA-256. PV names can be up to 253 characters.
func LabelValue(id string) string {
	if len(validation.IsValidLabelValue(id)) == 0 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h" + hex.EncodeToString(sum[:])[:40]
}

// Spread labels the pod and adds a hostname DoNotSchedule spread with
// maxSkew = limit / k. ok is false when k > limit.
func Spread(pod *corev1.Pod, limit, k int) ([]Op, bool) {
	skew := limit / k
	if skew < 1 {
		return nil, false
	}
	ops := labelOps(pod, map[string]string{SpreadLabel: "true"})
	tsc := corev1.TopologySpreadConstraint{
		MaxSkew:           int32(skew),
		TopologyKey:       HostnameKey,
		WhenUnsatisfiable: corev1.DoNotSchedule,
		LabelSelector:     &metav1.LabelSelector{MatchLabels: map[string]string{SpreadLabel: "true"}},
	}
	if pod.Spec.TopologySpreadConstraints == nil {
		ops = append(ops, Op{"add", "/spec/topologySpreadConstraints", []corev1.TopologySpreadConstraint{tsc}})
	} else {
		ops = append(ops, Op{"add", "/spec/topologySpreadConstraints/-", tsc})
	}
	ops = append(ops, annotateOp(pod, fmt.Sprintf("spread limit=%d volumes=%d maxSkew=%d", limit, k, skew)))
	return ops, true
}

// Slots labels the pod csi.volume-slots/<c>=<volume> for each volume and adds one
// required anti-affinity term per slot: no pod on the same node, in any
// namespace, may hold slot c with a different volume.
func Slots(pod *corev1.Pod, ids []string, slots []int, limit int) []Op {
	labels := map[string]string{}
	var terms []corev1.PodAffinityTerm
	var desc []string
	for i, id := range ids {
		key, val := SlotLabelKey(slots[i]), LabelValue(id)
		labels[key] = val
		desc = append(desc, fmt.Sprintf("%d=%s", slots[i], id))
		terms = append(terms, corev1.PodAffinityTerm{
			TopologyKey:       HostnameKey,
			NamespaceSelector: &metav1.LabelSelector{},
			LabelSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: key, Operator: metav1.LabelSelectorOpExists},
				{Key: key, Operator: metav1.LabelSelectorOpNotIn, Values: []string{val}},
			}},
		})
	}
	ops := labelOps(pod, labels)
	ops = append(ops, antiAffinityOps(pod, terms)...)
	ops = append(ops, annotateOp(pod, fmt.Sprintf("slots limit=%d %s", limit, strings.Join(desc, ","))))
	return ops
}

func antiAffinityOps(pod *corev1.Pod, terms []corev1.PodAffinityTerm) []Op {
	a := pod.Spec.Affinity
	switch {
	case a == nil:
		return []Op{{"add", "/spec/affinity", corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: terms}}}}
	case a.PodAntiAffinity == nil:
		return []Op{{"add", "/spec/affinity/podAntiAffinity", corev1.PodAntiAffinity{RequiredDuringSchedulingIgnoredDuringExecution: terms}}}
	case a.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil:
		return []Op{{"add", "/spec/affinity/podAntiAffinity/requiredDuringSchedulingIgnoredDuringExecution", terms}}
	}
	var ops []Op
	for _, t := range terms {
		ops = append(ops, Op{"add", "/spec/affinity/podAntiAffinity/requiredDuringSchedulingIgnoredDuringExecution/-", t})
	}
	return ops
}

func labelOps(pod *corev1.Pod, labels map[string]string) []Op {
	if pod.Labels == nil {
		return []Op{{"add", "/metadata/labels", labels}}
	}
	var ops []Op
	for _, k := range sortedKeys(labels) {
		ops = append(ops, Op{"add", "/metadata/labels/" + escape(k), labels[k]})
	}
	return ops
}

func annotateOp(pod *corev1.Pod, v string) Op {
	if pod.Annotations == nil {
		return Op{"add", "/metadata/annotations", map[string]string{MutatedAnnotate: v}}
	}
	return Op{"add", "/metadata/annotations/" + escape(MutatedAnnotate), v}
}

func escape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
