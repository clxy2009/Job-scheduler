// Package worker runs Linux jobs and keeps their status and output in memory.
// The job manager tracks job ownership. It identifies each caller by a
// single URI SAN in the urn:jobmanager:user: namespace of the verified client
// certificate. Library calls take no certificate or user ID.
//
// The worker requires Go 1.26 or later. It runs as root on 64-bit Linux
// 5.14 or later and uses cgroup.kill to stop jobs. It needs cgroup v2
// mounted at /sys/fs/cgroup with the cpu, memory and io controllers available.
//
// The job manager calls the planned constructor once at startup.
//
//	func New() (Worker, error)
//
// New takes an exclusive lock on /run/jobmanager.lock before cleaning up
// /sys/fs/cgroup/jobmanager. It returns an error immediately if the lock is
// held. The worker opens the file with close-on-exec and leaves it out of
// cmd.ExtraFiles, so a running job cannot keep the lock after a manager crash.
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

// Worker runs and tracks jobs. Its methods are safe for concurrent use.
type Worker interface {
	// Start runs command with args under the worker's fixed CPU, memory and disk
	// I/O limits. It returns the job ID after launch. Canceling ctx after launch
	// leaves the job running.
	Start(ctx context.Context, command string, args ...string) (string, error)

	// Lookup returns the job with the given ID, or false for an unknown ID.
	Lookup(id string) (Job, bool)

	// Shutdown rejects new jobs and stops existing ones. If ctx expires, the
	// caller stops waiting. Cleanup continues, and the worker holds the lock
	// until cleanup finishes.
	Shutdown(ctx context.Context) error
}

// Job is the handle the worker supplies through Lookup. Its methods are safe
// for concurrent use.
type Job interface {
	// Status returns a snapshot with its own copy of Args. Changes to the
	// snapshot don't affect the job or subsequent calls to Status.
	Status() Status

	// Output opens an independent reader at byte zero of the job's in-memory
	// stdout and stderr buffer. After the job finishes, the reader delivers
	// the remaining bytes, then returns EOF or the error that ended capture.
	// Finished jobs can be replayed for the lifetime of the worker.
	//
	// The worker uses io.Copy to drain its own pipe into the buffer. It can
	// wait for the main process and stop surviving children while capture
	// continues, including when a child still has stdout or stderr open.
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
