// Package effect holds what a declared function may do while it runs.
package effect

import (
	"context"
	"fmt"
)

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

// Check returns an error if a call with effect does more than the function running in ctx declares.
func Check(ctx context.Context, called string, effect Effect) error {
	caller, ok := ctx.Value(runningKey{}).(running)
	if !ok || effect <= caller.effect {
		return nil
	}
	return fmt.Errorf("%s is declared %s and called %s", caller.name, caller.effect, called)
}
