// Package safely keeps a bug that shows with one app, run or request from ending the whole process, as an unhandled panic does.
package safely

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// Panicked is a panic as an error.
type Panicked struct{ Value any }

func (p *Panicked) Error() string { return fmt.Sprintf("panic: %v", p.Value) }

// Panic turns a panic of the function that defers it into its error, and logs where it was.
func Panic(err *error) {
	if v := recover(); v != nil {
		slog.Error("a panic", "panic", v, "stack", string(debug.Stack()))
		*err = &Panicked{v}
	}
}

// Go runs fn on its own.
func Go(fn func()) {
	go func() {
		var err error
		defer Panic(&err)
		fn()
	}()
}

// Do runs fn and returns its error or its panic.
func Do(fn func() error) (err error) {
	defer Panic(&err)
	return fn()
}
