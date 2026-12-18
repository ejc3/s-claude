package sandbox

import (
	"os/exec"
	"testing"
	"time"
)

// A consumer that exits at once must not leave the transfer hanging on a producer that writes
// more than a pipe holds.
func TestPipeToConsumerFailsEarly(t *testing.T) {
	done := make(chan error, 1)
	go func() { done <- pipeTo(exec.Command("yes"), exec.Command("sh", "-c", "exit 3")) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pipeTo reported success for a failed consumer")
		}
	case <-time.After(120 * time.Second):
		t.Fatal("pipeTo hung after the consumer exited")
	}
}

func TestPipeToCopies(t *testing.T) {
	if err := pipeTo(exec.Command("printf", "abc"), exec.Command("sh", "-c", `[ "$(cat)" = abc ]`)); err != nil {
		t.Fatal(err)
	}
	if err := pipeTo(exec.Command("sh", "-c", "exit 4"), exec.Command("cat")); err == nil {
		t.Fatal("a failed producer was reported as success")
	}
}
