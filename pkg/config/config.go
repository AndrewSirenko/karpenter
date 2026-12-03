// Package config holds the settings a CSI driver Helm chart would render into a ConfigMap.
package config

import (
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

type Mode string

const (
	ModeOff    Mode = "off"
	ModeSpread Mode = "spread"
	ModeSlots  Mode = "slots"

	NodePoolLabel = "karpenter.sh/nodepool"
)

type Config struct {
	Mode Mode `json:"mode"`
	// DriverName is the CSI driver whose PVs are counted, ebs.csi.aws.com by default.
	DriverName string `json:"driverName"`
	// DefaultLimit mirrors the driver's configured per-node volume limit. 0 means unlimited.
	DefaultLimit int `json:"defaultLimit"`
	// NodePoolLimits overrides DefaultLimit for nodes of a Karpenter NodePool,
	// mirroring a Helm additionalDaemonSets entry pinned to that NodePool.
	NodePoolLimits map[string]int `json:"nodePoolLimits,omitempty"`
	// ExcludeNamespaces are never mutated. kube-system and the webhook's own
	// namespace are always added.
	ExcludeNamespaces []string `json:"excludeNamespaces,omitempty"`
}

func Default() Config {
	return Config{Mode: ModeSlots, DriverName: "ebs.csi.aws.com", DefaultLimit: 4}
}

func Load(path, ownNamespace string) (Config, error) {
	c := Default()
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return c, fmt.Errorf("reading config: %w", err)
		}
		if err := yaml.UnmarshalStrict(b, &c); err != nil {
			return c, fmt.Errorf("parsing config: %w", err)
		}
	}
	c.ExcludeNamespaces = append(c.ExcludeNamespaces, "kube-system")
	if ownNamespace != "" {
		c.ExcludeNamespaces = append(c.ExcludeNamespaces, ownNamespace)
	}
	return c, c.Validate()
}

func (c Config) Validate() error {
	switch c.Mode {
	case ModeOff, ModeSpread, ModeSlots:
	default:
		return fmt.Errorf("mode %q must be off, spread or slots", c.Mode)
	}
	if c.DriverName == "" {
		return fmt.Errorf("driverName is required")
	}
	if c.DefaultLimit < 0 {
		return fmt.Errorf("defaultLimit %d must be >= 0", c.DefaultLimit)
	}
	for np, l := range c.NodePoolLimits {
		if l < 0 {
			return fmt.Errorf("nodePoolLimits[%s] %d must be >= 0", np, l)
		}
	}
	return nil
}

func (c Config) Excluded(namespace string) bool {
	for _, ns := range c.ExcludeNamespaces {
		if ns == namespace {
			return true
		}
	}
	return false
}

// MaxLimit is the largest finite limit configured, which bounds the slot range.
func (c Config) MaxLimit() int {
	m := c.DefaultLimit
	for _, l := range c.NodePoolLimits {
		if l > m {
			m = l
		}
	}
	return m
}

// LimitFor returns the per-node limit that applies to the pod and the NodePools
// it was derived from. It is the smallest finite limit among the NodePools the
// pod can land on. A pod that does not pin a NodePool can land anywhere, so
// every configured limit applies. 0 means unlimited.
func (c Config) LimitFor(pod *corev1.Pod) (int, []string) {
	pools, pinned := candidateNodePools(pod)
	var limits []int
	if !pinned {
		limits = append(limits, c.DefaultLimit)
		for _, l := range c.NodePoolLimits {
			limits = append(limits, l)
		}
	} else {
		for _, p := range pools {
			if l, ok := c.NodePoolLimits[p]; ok {
				limits = append(limits, l)
			} else {
				limits = append(limits, c.DefaultLimit)
			}
		}
	}
	best := 0
	for _, l := range limits {
		if l > 0 && (best == 0 || l < best) {
			best = l
		}
	}
	return best, pools
}

// candidateNodePools reads karpenter.sh/nodepool from the nodeSelector and from
// required node affinity. pinned is false when some path leaves it open.
func candidateNodePools(pod *corev1.Pod) ([]string, bool) {
	if v, ok := pod.Spec.NodeSelector[NodePoolLabel]; ok {
		return []string{v}, true
	}
	a := pod.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil, false
	}
	terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		return nil, false
	}
	var pools []string
	for _, t := range terms {
		found := false
		for _, e := range t.MatchExpressions {
			if e.Key == NodePoolLabel && e.Operator == corev1.NodeSelectorOpIn {
				pools = append(pools, e.Values...)
				found = true
			}
		}
		if !found {
			return nil, false
		}
	}
	return pools, true
}
