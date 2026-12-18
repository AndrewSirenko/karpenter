package ginkgo

func Describe(text string, args ...any) bool      { return true }
func Context(text string, args ...any) bool       { return true }
func DescribeTable(text string, args ...any) bool { return true }
func It(text string, args ...any) bool            { return true }
func Entry(text any, args ...any) any             { return nil }
func BeforeEach(args ...any) bool                 { return true }
func Fail(message string, callerSkip ...int)      {}
func Skip(message string, callerSkip ...int)      {}
