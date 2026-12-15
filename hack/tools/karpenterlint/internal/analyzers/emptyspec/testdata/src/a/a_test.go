package a

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func double(x int) int { return 2 * x }

func expectDoubled(x, want int) { Expect(double(x)).To(Equal(want)) }

func checkDoubled(x, want int) { expectDoubled(x, want) }

func ExpectNoop() {}

type helper struct{}

func (helper) check() { Expect(true).To(BeTrue()) }

var _ = Describe("double", func() {
	It("asserts", func() {
		Expect(double(2)).To(Equal(4))
	})
	It("discards the result", func() { // want `spec "discards the result" makes no assertion, so it cannot fail`
		_ = double(2)
	})
	It("only skips", func() { // want `spec "only skips" makes no assertion, so it cannot fail`
		Skip("todo")
	})
	It("asserts through a helper", func() {
		checkDoubled(2, 4)
	})
	It("asserts through a closure", func() {
		check := func() { Expect(double(2)).To(Equal(4)) }
		check()
	})
	It("asserts through a method", func() {
		helper{}.check()
	})
	It("trusts Expect* helpers from other packages", func() {
		ExpectNoop()
	})
	It("fails explicitly", func() {
		if double(2) != 4 {
			Fail("bad")
		}
	})
	DescribeTable("empty table", // want `table "DescribeTable" makes no assertion; every Entry passes`
		func(x int) {
			double(x)
		},
		Entry("one", 1),
		Entry("two", 2),
	)
})
