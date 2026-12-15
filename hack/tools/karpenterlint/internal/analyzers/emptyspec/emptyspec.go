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

// Package emptyspec flags a Ginkgo It, or a DescribeTable function, that can
// never fail because nothing it calls asserts. An assertion is any gomega
// call, Ginkgo's Fail, any function named Expect*, or a same-package function
// or closure that reaches one of those. ginkgolinter covers the other half,
// an Expect with no matcher.
//
// kubernetes-sigs/karpenter#3737 removed specs that only called the code
// under test and discarded the result (pkg/metrics, balanced_scoring).
package emptyspec

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"

	"sigs.k8s.io/karpenter/hack/tools/karpenterlint/internal/ginkgospec"
)

var Analyzer = &analysis.Analyzer{
	Name: "emptyspec",
	Doc:  "flags Ginkgo specs that make no assertion (#3737)",
	Run:  run,
}

type checker struct {
	pass  *analysis.Pass
	funcs map[types.Object]*ast.BlockStmt
	memo  map[types.Object]int
}

func run(pass *analysis.Pass) (any, error) {
	c := &checker{pass: pass, funcs: map[types.Object]*ast.BlockStmt{}, memo: map[types.Object]int{}}
	for _, f := range pass.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Body != nil {
					c.funcs[pass.TypesInfo.Defs[x.Name]] = x.Body
				}
			case *ast.AssignStmt:
				for i, r := range x.Rhs {
					if fl, ok := r.(*ast.FuncLit); ok && i < len(x.Lhs) {
						if id, ok := x.Lhs[i].(*ast.Ident); ok {
							if o := pass.TypesInfo.ObjectOf(id); o != nil {
								c.funcs[o] = fl.Body
							}
						}
					}
				}
			case *ast.ValueSpec:
				for i, v := range x.Values {
					if fl, ok := v.(*ast.FuncLit); ok && i < len(x.Names) {
						c.funcs[pass.TypesInfo.Defs[x.Names[i]]] = fl.Body
					}
				}
			}
			return true
		})
	}
	reported := map[*ast.FuncLit]bool{}
	for _, f := range pass.Files {
		if !strings.HasSuffix(pass.Fset.File(f.Pos()).Name(), "_test.go") {
			continue
		}
		for _, s := range ginkgospec.Specs(pass.Fset, f) {
			if reported[s.Body] || c.asserts(s.Body.Body) {
				continue
			}
			reported[s.Body] = true
			if s.Table != nil {
				pass.Reportf(s.Table.Pos(), "table %q makes no assertion; every Entry passes (#3737)", ginkgospec.CallName(s.Table))
				continue
			}
			pass.Reportf(s.Call.Pos(), "spec %q makes no assertion, so it cannot fail (#3737)", s.Name)
		}
	}
	return nil, nil
}

func (c *checker) asserts(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(x ast.Node) bool {
		if found {
			return false
		}
		call, ok := x.(*ast.CallExpr)
		if !ok {
			return true
		}
		if strings.HasPrefix(ginkgospec.CallName(call), "Expect") {
			found = true
			return false
		}
		var id *ast.Ident
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			id = fun
		case *ast.SelectorExpr:
			id = fun.Sel
		}
		if id == nil {
			return true
		}
		o := c.pass.TypesInfo.ObjectOf(id)
		if o == nil {
			return true
		}
		if p := o.Pkg(); p != nil && (strings.HasPrefix(p.Path(), "github.com/onsi/gomega") || (strings.HasPrefix(p.Path(), "github.com/onsi/ginkgo") && o.Name() == "Fail")) {
			found = true
			return false
		}
		if c.objAsserts(o) {
			found = true
			return false
		}
		return true
	})
	return found
}

func (c *checker) objAsserts(o types.Object) bool {
	switch c.memo[o] {
	case 1, 3:
		return false
	case 2:
		return true
	}
	body, ok := c.funcs[o]
	if !ok {
		c.memo[o] = 3
		return false
	}
	c.memo[o] = 1
	if c.asserts(body) {
		c.memo[o] = 2
		return true
	}
	c.memo[o] = 3
	return false
}
