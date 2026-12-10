// Package worker runs Linux jobs and keeps their status and output in memory.
// The planned constructor, New() (Worker, error), acquires the host lock and
// cleans up leftover jobs before returning. The caller owns the worker and
// calls Shutdown when it is done.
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

// Worker owns the jobs started on one host. Its methods are safe for concurrent use.
type Worker interface {
	// Start runs command with args and returns the job ID after launch.
	// Canceling ctx after launch leaves the job running.
	Start(ctx context.Context, command string, args ...string) (string, error)

	// Lookup returns the job with the given ID. It returns false for an unknown ID.
	Lookup(id string) (Job, bool)

	// Shutdown rejects new jobs and stops existing ones. If ctx expires, the
	// caller stops waiting and cleanup continues.
	Shutdown(ctx context.Context) error
}

// Job is a handle to one launched job. Its methods are safe for concurrent use.
type Job interface {
	// Status returns a snapshot. The caller may modify its Args slice.
	Status() Status

	// Output opens an independent reader at byte zero of combined stdout and
	// stderr. It follows new bytes until completion, then returns EOF after
	// the last byte. Closing the reader or canceling ctx ends this reader's
	// stream. The job and other readers continue.
	Output(ctx context.Context) io.ReadCloser

	// Stop kills the job and its descendants and waits for the processes to
	// exit and output to drain. Repeated calls on a finished job succeed.
	// Canceling ctx ends the wait. A termination already requested continues.
	Stop(ctx context.Context) error
}

// Status describes the main process and the job's current state.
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
