//go:build unix

package transcode

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRunFFmpegRecoveryPreservesParentErrorAndReapsProcess(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		want error
	}{
		{name: "active", want: ErrWorker},
		{name: "canceled", want: context.Canceled},
		{name: "deadline", want: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.want == context.DeadlineExceeded {
				parent = workerDeadlineContext{Context: parent}
			}
			var pid int
			err := runFFmpeg(parent, path, runSpec{
				Plan:     Plan{Container: "ts"},
				Timeline: Timeline{Cuts: []int64{0}},
				Started: func(processID int) {
					pid = processID
					if test.want != ErrWorker {
						cancel()
					}
					panic("worker callback failed")
				},
			})
			if pid == 0 {
				t.Fatal("worker did not start")
			}
			if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
				t.Fatalf("signal check after worker cleanup = %v, want %v", err, syscall.ESRCH)
			}
			if err != test.want {
				t.Fatalf("worker error = %v, want %v", err, test.want)
			}
		})
	}
}

type workerDeadlineContext struct{ context.Context }

func (c workerDeadlineContext) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}
