package gomega

type Assertion interface {
	To(matcher any, optionalDescription ...any) bool
}

func Expect(actual any, extra ...any) Assertion { return nil }
func Equal(expected any) any                    { return nil }
func BeTrue() any                               { return nil }
