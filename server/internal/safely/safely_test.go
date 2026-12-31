package safely

import (
	"errors"
	"testing"
)

func TestSafely(t *testing.T) {
	no := errors.New("no")
	if err := Do(func() error { return no }); err != no {
		t.Error(err)
	}
	var p *Panicked
	if err := Do(func() error { var m map[string]int; m["a"] = 1; return nil }); !errors.As(err, &p) || err.Error() != "panic: assignment to entry in nil map" {
		t.Error(err)
	}
	done := make(chan bool)
	Go(func() { defer close(done); panic("not the end of the process") })
	<-done
}
