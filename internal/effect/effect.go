// Package effect holds what a declared function may do while it runs.
package effect

import "context"

type Effect int

const (
	Read Effect = iota
	Write
	Destructive
)

func (e Effect) String() string { return [...]string{"read", "write", "destructive"}[e] }

type Writer interface{ declaredWrite() }

type Destroyer interface{ declaredDestructive() }

type MayWrite struct{}

func (MayWrite) declaredWrite() {}

type MayDestroy struct{}

func (MayDestroy) declaredDestructive() {}

type runningKey struct{}

type running struct {
	name   string
	effect Effect
}

// Run returns the context in which the function called name runs.
func Run(ctx context.Context, name string, effect Effect) context.Context {
	return context.WithValue(ctx, runningKey{}, running{name, effect})
}

// Running returns the function running in ctx and its effect, which is Destructive if there is none.
func Running(ctx context.Context) (string, Effect) {
	if function, ok := ctx.Value(runningKey{}).(running); ok {
		return function.name, function.effect
	}
	return "", Destructive
}
