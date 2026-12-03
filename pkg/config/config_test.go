package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func podWithNodeSelector(np string) *corev1.Pod {
	return &corev1.Pod{Spec: corev1.PodSpec{NodeSelector: map[string]string{NodePoolLabel: np}}}
}

func podWithAffinity(terms ...[]string) *corev1.Pod {
	var st []corev1.NodeSelectorTerm
	for _, pools := range terms {
		t := corev1.NodeSelectorTerm{}
		if pools != nil {
			t.MatchExpressions = []corev1.NodeSelectorRequirement{{Key: NodePoolLabel, Operator: corev1.NodeSelectorOpIn, Values: pools}}
		} else {
			t.MatchExpressions = []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}
		}
		st = append(st, t)
	}
	return &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: st},
	}}}}
}

func TestLimitFor(t *testing.T) {
	cfg := Config{Mode: ModeSlots, DriverName: "d", DefaultLimit: 4, NodePoolLimits: map[string]int{"big": 16, "tiny": 2, "open": 0}}
	tests := map[string]struct {
		pod  *corev1.Pod
		want int
	}{
		"no nodepool pin takes the smallest finite limit": {&corev1.Pod{}, 2},
		"pinned to a pool without override":               {podWithNodeSelector("burst"), 4},
		"pinned to an override pool":                      {podWithNodeSelector("big"), 16},
		"pinned to an unlimited pool":                     {podWithNodeSelector("open"), 0},
		"affinity over two pools takes the min":           {podWithAffinity([]string{"big", "burst"}), 4},
		"affinity term without nodepool is unpinned":      {podWithAffinity([]string{"big"}, nil), 2},
		"affinity over unlimited and big":                 {podWithAffinity([]string{"open", "big"}), 16},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, _ := cfg.LimitFor(tc.pod)
			if got != tc.want {
				t.Fatalf("LimitFor = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestLimitForUnlimitedDefault(t *testing.T) {
	cfg := Config{DefaultLimit: 0}
	if got, _ := cfg.LimitFor(&corev1.Pod{}); got != 0 {
		t.Fatalf("LimitFor = %d, want 0 (unlimited)", got)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte("mode: spread\ndriverName: ebs.csi.aws.com\ndefaultLimit: 4\nnodePoolLimits: {burst: 3}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p, "csi-volume-slots")
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Mode: ModeSpread, DriverName: "ebs.csi.aws.com", DefaultLimit: 4, NodePoolLimits: map[string]int{"burst": 3},
		ExcludeNamespaces: []string{"kube-system", "csi-volume-slots"}}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("Load = %+v, want %+v", cfg, want)
	}
	if !cfg.Excluded("kube-system") || !cfg.Excluded("csi-volume-slots") || cfg.Excluded("default") {
		t.Fatal("Excluded mismatch")
	}
	if cfg.MaxLimit() != 4 {
		t.Fatalf("MaxLimit = %d, want 4", cfg.MaxLimit())
	}
}

func TestLoadRejects(t *testing.T) {
	for name, body := range map[string]string{
		"bad mode":       "mode: nope\n",
		"negative limit": "defaultLimit: -1\n",
		"unknown field":  "maxVolumes: 4\n",
		"empty driver":   "driverName: \"\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.yaml")
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(p, ""); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}
