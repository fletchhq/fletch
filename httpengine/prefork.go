package httpengine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// PreforkWorkerEnv is set, to the worker's number from 1, in the
// environment of each worker process Prefork starts.
const PreforkWorkerEnv = "HTTPENGINE_PREFORK_WORKER"

// preforkStopTimeout is how long Prefork waits for workers to exit after
// SIGTERM before it kills them.
const preforkStopTimeout = 30 * time.Second

// Prefork serves with n processes instead of one. Call it first in main,
// before opening listeners, pools, or anything else a process owns.
//
// In the starting process it runs n copies of the program, with its
// arguments and environment plus GOMAXPROCS=1 and PreforkWorkerEnv, and
// returns worker false once they have all exited: after ctx is done, when
// it sends each one SIGTERM (and SIGKILL 30s later), or after one exits on
// its own, when it stops the rest and returns an error naming it. In a
// worker it returns worker true at once; the program then serves as
// usual, listening with Listen on a fixed port, which SO_REUSEPORT lets
// every worker share. A worker gets SIGTERM if the starting process dies.
//
// The kernel spreads connections over the workers only on Linux.
// Elsewhere, or with n < 2, Prefork returns worker true at once and the
// program serves in this one process. Workers share no memory: each has
// its own in-process caches, sessions, and queues.
func Prefork(ctx context.Context, n int) (worker bool, err error) {
	if os.Getenv(PreforkWorkerEnv) != "" {
		go watchParent(os.Getppid())
		return true, nil
	}
	if n < 2 {
		return true, nil
	}
	if runtime.GOOS != "linux" {
		slog.Warn("httpengine: prefork spreads connections only on Linux; serving in one process", "os", runtime.GOOS)
		return true, nil
	}
	return false, superviseWorkers(ctx, n, os.Args)
}

// superviseWorkers runs n workers of the program args[0] names with
// args[1:], and waits for them as Prefork describes.
func superviseWorkers(ctx context.Context, n int, args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	type exit struct {
		worker int
		err    error
	}
	exits := make(chan exit, n)
	var procs []*os.Process
	var failed error
	for i := 1; i <= n; i++ {
		cmd := exec.Command(exe, args[1:]...)
		cmd.Env = append(os.Environ(), PreforkWorkerEnv+"="+strconv.Itoa(i), "GOMAXPROCS=1")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.SysProcAttr = workerProcAttr()
		if err := cmd.Start(); err != nil {
			failed = fmt.Errorf("httpengine: starting prefork worker %d: %w", i, err)
			break
		}
		procs = append(procs, cmd.Process)
		go func() { exits <- exit{i, cmd.Wait()} }()
	}
	running := len(procs)
	if failed == nil {
		select {
		case <-ctx.Done():
		case e := <-exits:
			running--
			failed = fmt.Errorf("httpengine: prefork worker %d exited: %v", e.worker, e.err)
			if e.err == nil {
				failed = fmt.Errorf("httpengine: prefork worker %d exited", e.worker)
			}
		}
	}
	for _, p := range procs {
		_ = p.Signal(syscall.SIGTERM)
	}
	kill := time.NewTimer(preforkStopTimeout)
	defer kill.Stop()
	for running > 0 {
		select {
		case <-exits:
			running--
		case <-kill.C:
			for _, p := range procs {
				_ = p.Kill()
			}
		}
	}
	return failed
}

// watchParent sends this worker SIGTERM when the process that started it
// is gone, which makes the worker's parent change.
func watchParent(ppid int) {
	for range time.Tick(500 * time.Millisecond) {
		if os.Getppid() != ppid {
			if p, err := os.FindProcess(os.Getpid()); err == nil {
				_ = p.Signal(syscall.SIGTERM)
			}
			return
		}
	}
}
