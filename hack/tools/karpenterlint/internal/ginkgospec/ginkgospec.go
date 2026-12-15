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

// Package ginkgospec walks the Ginkgo container tree of a test file and
// yields each It and table Entry with the setup that runs before it.
package ginkgospec

import (
	"bytes"
	"go/ast"
	"go/printer"
	"go/scanner"
	"go/token"
	"strings"
)

var (
	containers = names("Describe", "FDescribe", "PDescribe", "XDescribe", "Context", "FContext", "PContext", "XContext", "When", "FWhen", "PWhen", "XWhen")
	tables     = names("DescribeTable", "FDescribeTable", "PDescribeTable", "XDescribeTable")
	its        = names("It", "FIt", "PIt", "XIt", "Specify", "FSpecify", "PSpecify", "XSpecify")
	entries    = names("Entry", "FEntry", "PEntry", "XEntry")
)

func names(s ...string) map[string]bool {
	m := map[string]bool{}
	for _, n := range s {
		m[n] = true
	}
	return m
}

type Spec struct {
	Call  *ast.CallExpr
	Name  string
	Body  *ast.FuncLit
	Setup string
	Args  string
	Table *ast.CallExpr
}

func CallName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func Specs(fset *token.FileSet, f *ast.File) []Spec {
	w := &walker{fset: fset}
	ast.Inspect(f, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if containers[CallName(c)] || tables[CallName(c)] {
			w.node(c, nil)
			return false
		}
		return true
	})
	return w.specs
}

type walker struct {
	fset  *token.FileSet
	specs []Spec
}

func Src(fset *token.FileSet, n ast.Node) string {
	var b bytes.Buffer
	_ = printer.Fprint(&b, fset, n)
	src := b.Bytes()
	var s scanner.Scanner
	s.Init(token.NewFileSet().AddFile("", -1, len(src)), src, nil, 0)
	var out []string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if lit == "" || tok == token.SEMICOLON {
			lit = tok.String()
		}
		out = append(out, lit)
	}
	return strings.Join(out, " ")
}

func text(fset *token.FileSet, e ast.Expr) string {
	if bl, ok := e.(*ast.BasicLit); ok && bl.Kind == token.STRING {
		return strings.Trim(bl.Value, "`\"")
	}
	return Src(fset, e)
}

func lastFunc(args []ast.Expr) *ast.FuncLit {
	for i := len(args) - 1; i >= 0; i-- {
		if fl, ok := args[i].(*ast.FuncLit); ok {
			return fl
		}
	}
	return nil
}

func (w *walker) node(c *ast.CallExpr, setup []string) {
	name := CallName(c)
	if tables[name] {
		w.table(c, setup)
		return
	}
	body := lastFunc(c.Args)
	if body == nil {
		return
	}
	var own []string
	for _, st := range body.Body.List {
		if !w.isChild(st) {
			own = append(own, Src(w.fset, st))
		}
	}
	setup = append(append([]string{}, setup...), own...)
	ast.Inspect(body.Body, func(n ast.Node) bool {
		cc, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		cn := CallName(cc)
		switch {
		case containers[cn] || tables[cn]:
			w.node(cc, setup)
			return false
		case its[cn]:
			if fl := lastFunc(cc.Args); fl != nil && len(cc.Args) > 0 {
				w.specs = append(w.specs, Spec{Call: cc, Name: text(w.fset, cc.Args[0]), Body: fl, Setup: strings.Join(setup, "\n")})
			}
			return false
		}
		return true
	})
}

func (w *walker) isChild(st ast.Stmt) bool {
	found := false
	ast.Inspect(st, func(n ast.Node) bool {
		if cc, ok := n.(*ast.CallExpr); ok {
			cn := CallName(cc)
			if containers[cn] || tables[cn] || its[cn] {
				found = true
			}
		}
		return !found
	})
	return found
}

func (w *walker) table(c *ast.CallExpr, setup []string) {
	var body *ast.FuncLit
	for _, a := range c.Args[1:] {
		if fl, ok := a.(*ast.FuncLit); ok {
			body = fl
			break
		}
	}
	if body == nil {
		return
	}
	s := strings.Join(setup, "\n")
	for _, a := range c.Args {
		ec, ok := a.(*ast.CallExpr)
		if !ok || !entries[CallName(ec)] || len(ec.Args) == 0 {
			continue
		}
		var args []string
		for _, x := range ec.Args[1:] {
			args = append(args, Src(w.fset, x))
		}
		w.specs = append(w.specs, Spec{Call: ec, Name: text(w.fset, ec.Args[0]), Body: body, Setup: s, Args: strings.Join(args, ", "), Table: c})
	}
}
