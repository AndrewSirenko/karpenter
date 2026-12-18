package a

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func double(x int) int { return 2 * x }

var _ = Describe("double", func() {
	var in int
	BeforeEach(func() { in = 2 })
	It("doubles", func() {
		Expect(double(in)).To(Equal(4))
	})
	It("doubles again", func() { // want `spec "doubles again" has the same setup and body as "doubles" at a_test.go:13`
		// a comment does not make it different
		Expect(double(in)).To(Equal(4))
	})
	It("doubles a literal", func() {
		Expect(double(3)).To(Equal(6))
	})
	Context("with other setup", func() {
		BeforeEach(func() { in = 3 })
		It("doubles", func() {
			Expect(double(in)).To(Equal(4))
		})
	})
	Context("with a container variable", func() {
		in := 5
		It("doubles", func() {
			Expect(double(in)).To(Equal(4))
		})
	})
	DescribeTable("table",
		func(x, want int) {
			Expect(double(x)).To(Equal(want))
		},
		Entry("one", 1, 2),
		Entry("two", 2, 4),
		Entry("one again", 1, 2), // want `spec "one again" has the same setup and body as "one" at a_test.go:39`
	)
	DescribeTable("same function, other table",
		func(x, want int) {
			Expect(double(x)).To(Equal(want))
		},
		Entry("one", 1, 2), // want `spec "one" has the same setup and body as "one" at a_test.go:39`
		Entry("three", 3, 6),
	)
})
