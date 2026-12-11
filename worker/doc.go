// Package worker runs Linux jobs and keeps their status and output in memory.
// The planned constructor, New() (Worker, error), takes an exclusive advisory
// lock on /run/jobmanager.lock before cleaning up /sys/fs/cgroup/jobmanager.
// If another instance holds the lock, New immediately returns an error.
// This keeps a second job manager from cleaning up the running instance's jobs.
// Call Shutdown when done. The worker holds the lock through shutdown cleanup.
package worker

import (
	"context"
	"errors"
	"io"
	"syscall"
)

// ErrBadCommand means the command was empty or could not be executed.
var ErrBadCommand = errors.New("cannot execute command")

// ErrShutdown means the worker has stopped accepting new jobs.
var ErrShutdown = errors.New("worker is shutting down")

// Worker is implemented by this package and returned by New. Its methods are
// safe for concurrent use.
type Worker interface {
	// Start runs command with args under the library's fixed CPU, memory and
	// disk I/O limits. It returns the job ID after launch.
	// Canceling ctx after launch leaves the job running.
	Start(ctx context.Context, command string, args ...string) (string, error)

	// Lookup returns the job with the given ID. It returns false for an unknown ID.
	Lookup(id string) (Job, bool)

	// Shutdown rejects new jobs and stops existing ones. If ctx expires, the
	// caller stops waiting and cleanup continues.
	Shutdown(ctx context.Context) error
}

// Job is the handle the worker supplies through Lookup. Its methods are safe
// for concurrent use.
type Job interface {
	// Status returns a snapshot. The caller may modify its Args slice.
	Status() Status

	// Output opens an independent reader at byte zero of the job's in-memory
	// stdout and stderr buffer. After the job finishes, the reader delivers
	// the remaining bytes, then returns EOF or the error that ended capture.
	// Finished jobs can be replayed for the lifetime of the worker.
	//
	// Call Close when done reading. It is safe to call more than once or during
	// Read. Close unblocks a waiting Read and stops delivery of buffered bytes
	// to this reader. The job and other readers continue.
	Output() io.ReadCloser

	// Stop kills the job and its descendants and waits for the processes to
	// exit and output to drain. Repeated calls on a finished job succeed.
	// Canceling ctx ends the wait. A termination already requested continues.
	Stop(ctx context.Context) error
}

// Status describes the main process and the job's current state. Ownership is
// tracked by the job manager, which adds the owner to the gRPC StatusResponse.
type Status struct {
	ID       string
	Command  string
	Args     []string
	State    State
	ExitCode *int           // Set on a normal exit, including exit code zero.
	Signal   syscall.Signal // Signal that ended the process, or zero.
}

// State is the state of a job after launch.
type State string

const (
	// Running includes the time spent draining output and cleaning up descendants.
	Running State = "running"
	// Exited means the main process exited or was signaled, except in the Stopped case.
	Exited State = "exited"
	// Stopped means Stop or Shutdown requested termination and the main process died of SIGKILL.
	Stopped State = "stopped"
)
