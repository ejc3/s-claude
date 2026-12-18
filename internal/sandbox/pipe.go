package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// pipeTo runs producer | consumer. The parent keeps neither end of the pipe, so if the consumer
// exits early the producer gets EPIPE instead of blocking on a full pipe; a failed consumer also
// kills the producer. Both are always waited for.
func pipeTo(producer, consumer *exec.Cmd) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	var errP, errC strings.Builder
	producer.Stdout, consumer.Stdin = w, r
	if producer.Stderr == nil {
		producer.Stderr = &errP
	}
	if consumer.Stderr == nil {
		consumer.Stderr = &errC
	}
	if err := consumer.Start(); err != nil {
		r.Close()
		w.Close()
		return err
	}
	r.Close()
	if err := producer.Start(); err != nil {
		w.Close()
		_ = consumer.Wait()
		return err
	}
	w.Close()
	cerr := consumer.Wait()
	if cerr != nil && producer.Process != nil {
		_ = producer.Process.Kill()
	}
	perr := producer.Wait()
	switch {
	case cerr != nil:
		return fmt.Errorf("%v: %s", cerr, strings.TrimSpace(errC.String()))
	case perr != nil:
		return fmt.Errorf("%v: %s", perr, strings.TrimSpace(errP.String()))
	}
	return nil
}
