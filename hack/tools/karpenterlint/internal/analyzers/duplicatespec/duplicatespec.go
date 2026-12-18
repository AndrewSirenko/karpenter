/*
Copyright The Kubernetes Authors.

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

// Package duplicatespec flags a Ginkgo It whose enclosing setup and body are
// identical to an earlier It in the same package, and an Entry whose table,
// setup and parameters are identical to an earlier Entry. Spec names and
// comments are ignored, so a copy that was renamed but never changed is
// still caught.
//
// kubernetes-sigs/karpenter#3737 removed 41 such copies, including a second
// copy of the Custom Constraints contexts in provisioning/scheduling. Three
// more on main were copies by accident: a TerminationGracePeriod spec that
// lost its setup in #2033, a "prov os = linux" spec pasted as windows, and a
// priceAdjustment table that set Price.
package duplicatespec

import (
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"

	"sigs.k8s.io/karpenter/hack/tools/karpenterlint/internal/ginkgospec"
)

var Analyzer = &analysis.Analyzer{
	Name: "duplicatespec",
	Doc:  "flags Ginkgo specs with the same setup and body as an earlier spec in the package (#3737)",
	Run:  run,
}

type key struct{ setup, body, args string }

func run(pass *analysis.Pass) (any, error) {
	seen := map[key]ginkgospec.Spec{}
	for _, f := range pass.Files {
		if !strings.HasSuffix(pass.Fset.File(f.Pos()).Name(), "_test.go") {
			continue
		}
		for _, s := range ginkgospec.Specs(pass.Fset, f) {
			k := key{setup: s.Setup, body: ginkgospec.Src(pass.Fset, s.Body.Body), args: s.Args}
			if s.Table != nil {
				k.args = "entry:" + k.args
			}
			first, dup := seen[k]
			if !dup {
				seen[k] = s
				continue
			}
			pass.Reportf(s.Call.Pos(), "spec %q has the same setup and body as %q at %s; delete it or make it test something else (#3737)", s.Name, first.Name, short(pass.Fset.Position(first.Call.Pos())))
		}
	}
	return nil, nil
}

func short(p token.Position) string {
	name := p.Filename
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	p.Filename = name
	p.Column = 0
	return p.String()
}
