# Job Scheduler

## Summary

We will design a service that lets users run arbitrary commands on a single
64-bit Linux host through a CLI. Users can start a job, follow its output, check
its status and stop it. The service must control who can access each job
and limit how much CPU, memory and disk I/O it can use.

## Functional requirements

- Start a job from a command and its arguments and return a job ID.
- Look up a job's status by ID.
- Stream combined stdout and stderr from the first byte and follow new output
  until the job finishes.
- Stop a job and terminate all its remaining processes, including descendants.

## Non-functional requirements

- Let concurrent clients read the same job's output independently. A slow
  reader must not delay the job or other readers.
- Authenticate clients with mTLS. Users may access their own jobs, and an
  admin may access any job.
- The worker applies the same fixed CPU, memory and disk I/O limits to each
  job in its own cgroup. The values are listed under Resource control.
- Run on a single host. Keep job records and output in memory for the
  lifetime of the server process.

## User workflows

In these examples, `user 1` runs `jobctl`. The CLI verifies the job manager's
certificate, and the job manager verifies the client certificate. On each
request the job manager checks what `user 1` is allowed to do.

### Start a job

```sh
$ jobctl start -- sh -c 'for i in 1 2 3; do echo tick $i; sleep 1; done'
K7Q2ZJ4XN5WAR3TFB6MDVYH2LE
```

The CLI sends the command and its arguments to the job manager. The worker
uses `crypto/rand` to generate 16 random bytes and encodes them in Base32
without padding. The resulting 26 characters form the job ID.

The worker starts the process inside a cgroup with CPU, memory and disk I/O limits.
The job manager records `user 1` as the owner and returns the job ID. Closing
the CLI leaves the job running. If the executable cannot start, the caller
gets an error and no job is recorded. If the reply is lost after launch,
the job can keep running without the caller knowing its ID.

### Follow output

```sh
$ jobctl logs K7Q2ZJ4XN5WAR3TFB6MDVYH2LE
tick 1
tick 2
tick 3
```

`logs` calls `StreamOutput`. The caller gets the combined stdout and stderr from
byte zero and then sees new bytes as the job writes them. A second terminal
gets its own copy of the stream from the beginning. Ctrl-C closes only that
reader. Reconnecting replays the output, including after the job finishes.

### Check status

```sh
$ jobctl status K7Q2ZJ4XN5WAR3TFB6MDVYH2LE
ID:       K7Q2ZJ4XN5WAR3TFB6MDVYH2LE
Owner:    user 1
Command:  sh -c "for i in 1 2 3; do echo tick $i; sleep 1; done"
State:    exited (code 0)
```

The client gets a job ID only after the process starts. There is no
submission queue. Setup happens inside Start, and a launch error is returned
to that caller. Once a job has an ID, Status reports one of three states.

| State | Meaning |
| --- | --- |
| Running | The job is still active or finishing cleanup. A sleeping process and a job draining its last output both appear here. |
| Exited | The main process returned an exit code (including nonzero), or a signal ended it outside the Stopped case. For example, `exit 1` gives Exited with code 1. |
| Stopped | Stop or server shutdown requested termination and the main process died of SIGKILL. |

The owner (`user 1`) and an admin can query this job. If `user 2` queries the
same ID, the job manager returns `NotFound`, just as it would for an unknown
ID. The same ownership check applies to logs and Stop.

### Stop a job

```sh
$ jobctl start -- sleep 1000
3M5TQ7ZB2KXW4RYD6NAPFHJLUE
$ jobctl stop 3M5TQ7ZB2KXW4RYD6NAPFHJLUE
```

`Stop` sends SIGKILL to the job's entire cgroup, including descendants. A
successful return means all of its processes have exited and its captured
output is ready to replay. Calling Stop again succeeds and preserves the
final status. If the main process exited normally just as the caller issued Stop,
its status still shows its actual exit code.

The CLI gives Start, Status and Stop ten seconds per RPC. That deadline does
not limit how long a job can run. If Stop times out after sending the signal,
the caller can check status or retry. A log stream can stay open until the job
finishes or the reader disconnects.

## Architecture

`jobctl` is the CLI. It calls the `job.v1.JobManager` gRPC service over
mTLS. The job manager (`jobmanager`) is the server process that implements
this service. It checks the caller's identity and job ownership, then uses
one `worker.Worker` instance from the in-process Go library to run and track jobs.

## End-to-end workflow

```mermaid
sequenceDiagram
    participant C as jobctl
    participant M as jobmanager
    participant W as worker library
    participant L as Linux
    C->>M: Start(command, args)
    M->>W: Start(command, args)
    W->>L: Start process in its cgroup
    W-->>M: Job ID
    M->>M: Record owner
    M-->>C: Job ID
    Note over C,M: Status, logs and stop require owner or admin access
    C->>M: StreamOutput(job ID)
    M->>W: Look up job and call Job.Output()
    W-->>M: Output as it becomes available
    M-->>C: Stream bytes
    opt Client requests stop while the job runs
        C->>M: Stop(job ID)
        M->>W: Stop job
        W->>L: Kill processes in cgroup
    end
    L-->>W: Processes exit and output pipe drains
    W->>W: Record final status and mark output complete
```

### Start

The worker creates a cgroup for the new job, applies every resource limit
and creates one pipe for stdout and stderr. It executes the supplied command
and arguments directly. A shell runs only if the caller explicitly requests
one, as in the CLI example.

The worker sets Go's `UseCgroupFD` and passes the target directory's file
descriptor in `CgroupFD`. Linux creates the process inside that cgroup with
`clone3(CLONE_INTO_CGROUP)`, before it can fork. Its children inherit cgroup
membership. If the kernel cannot place the process there at launch, Start
fails. The job starts as `nobody` in its own session, with no controlling
terminal. If setup or execution fails, the worker cleans up and returns the error.

### Running and completion

Output capture starts with the process and continues even when no client is
reading. Separately, the worker waits for the main process to exit. At
that point it kills any descendants still in the cgroup. Otherwise a child
could outlive the job and hold its output pipe open.

A process can close its output and still be running. Once the pipe drains,
the worker tries to remove the job's cgroup. Linux only removes an empty
cgroup, so the worker retries on `EBUSY`. If the directory still exists
but removal fails for another reason, the worker checks `cgroup.events`
for `populated 0`. Once the worker confirms that no live processes remain,
it publishes the final status before readers see EOF.

If a process outside the job holds the write end of the pipe, the cgroup
can empty before the worker sees EOF. Status stays Running during that
wait, and a Stop caller can reach its deadline.

### Stop

Stop records the request and uses `cgroup.kill` to send SIGKILL to the whole
cgroup. This also reaches children that created their own process group or
session. Concurrent Stop calls wait for the same completion. A failed kill
is returned to the caller and can be retried. If cleanup after a natural
exit fails to send the kill, the worker logs it and Stop can retry.

A process in uninterruptible sleep may still be exiting when the caller's
deadline passes. The job stays Running until cleanup finishes.

### Shutdown and crash recovery

On SIGINT or SIGTERM the job manager stops accepting work, calls the worker's
`Shutdown` and gives active streams time to finish, all within one ten-second
deadline. A start racing with shutdown is either rejected or included in
cleanup. Even if shutdown times out, the worker keeps the host lock until
cleanup finishes or the server process exits.

If the job manager crashes, job records and output are lost, but child
processes can survive. The prototype runs one job manager per host and uses
`/sys/fs/cgroup/jobmanager` for all jobs. A second instance would see the
first instance's live jobs as leftovers and kill them during startup.
Before touching that subtree, the worker takes an
exclusive, nonblocking file lock on `/run/jobmanager.lock` and holds it for
its lifetime. If another instance holds the lock, startup fails. Independent
job managers on one host could each use a separate subtree and lock.

The worker opens the lock file with `os.OpenFile`, which sets `O_CLOEXEC`
on Linux, and leaves it out of `cmd.ExtraFiles`. A child briefly inherits
the descriptor at fork. The kernel closes its copy at exec, so a surviving
job cannot keep the lock after the job manager crashes.

After taking the lock, the worker kills leftover job cgroups, waits for them
to empty and removes them. This sweep has one shared ten-second deadline.
Groups still populated at the deadline are logged and left in place.

## Worker

The worker owns the host's in-memory job table. Each job protects its own
status and output, so waiting for one job to exit leaves the others usable.
The job manager keeps the ownership records and adds the owner when building
the gRPC `StatusResponse` from `worker.Status`. Library callers can use the
worker without a certificate.

### Go library API

The job manager uses two Go interfaces, `worker.Worker` and `worker.Job`.
The worker package supplies the Linux implementations. Another implementation
can satisfy either interface without changing how the job manager calls it.
The constructor is `func New() (Worker, error)`. The job manager calls it
once at startup, uses that worker for all jobs, gets a `Job` handle from
`Lookup`, and calls `Shutdown` when it exits.
The GoDoc is in `worker/doc.go`.

| Worker method | Behavior |
| --- | --- |
| `Start(ctx context.Context, command string, args ...string) (string, error)` | Copies the arguments and returns an ID once the process starts. Canceling the call after launch leaves the job running. |
| `Lookup(id string) (Job, bool)` | Returns a handle to a running or finished job. An unknown ID returns false. |
| `Shutdown(ctx context.Context) error` | Rejects new jobs and stops existing ones. If the context expires, cleanup continues. |

| Job method | Behavior |
| --- | --- |
| `Status() Status` | Returns a snapshot of the ID, command and state with a separate copy of the arguments. A finished job also reports an exit code or signal. |
| `Output() io.ReadCloser` | Opens an independent reader at byte zero of combined stdout and stderr. It follows new output through completion. Call `Close` to stop this reader and unblock a pending `Read`. |
| `Stop(ctx context.Context) error` | Stops the job and its descendants and waits for output to drain. Canceling the wait leaves termination in progress. Stopping a finished job succeeds. |

`ErrBadCommand` means the command was empty or could not be executed.
`ErrShutdown` means the worker has stopped accepting jobs.

## Resource control

At startup the worker enables the CPU, memory and I/O controllers for the
job subtree and checks for `cgroup.kill`. The server runs outside that subtree.
To keep the prototype simple, the worker library uses the built-in defaults
below for every job. Each Start applies them to the new job's child cgroup.

| File               | Value                          | Effect                                          |
| ------------------ | ------------------------------ | ----------------------------------------------- |
| `cpu.max`          | `50000 100000`                 | 0.5 CPU                                         |
| `memory.max`       | `512M`                         | 512 MiB limit. At the limit, the kernel first tries to reclaim memory. |
| `memory.swap.max`  | `0`                            | Disables swap for the job when swap accounting is available. |
| `memory.oom.group` | `1`                            | If reclaim fails and the cgroup OOM killer runs, it treats the job as a group. |
| `io.max`           | `<MAJ:MIN> rbps=10485760 wbps=10485760` for each disk | 10 MiB/s each for reads and writes charged to the job on that disk |

At each Start the worker enumerates whole block devices under `/sys/block`,
including loop, device-mapper and md devices. It applies `io.max` to each
device before launch. If no disk is found or any limit cannot be applied,
Start fails. A disk attached later is covered for subsequent jobs.
On filesystems without cgroup writeback support, the kernel charges buffered
writes to the root cgroup. Even on a supported filesystem, writes from jobs
sharing a file can be charged to one job.

## Output streaming

The worker connects stdout and stderr to the write end of an `os.Pipe` and
closes its own copy of that end after launch. Inside the job manager, one
goroutine per job runs `io.Copy(jobOutput, readEnd)` even when nobody is
reading logs. Each write appends a copy of the bytes to the job's in-memory
buffer. When `io.Copy` returns, the goroutine closes the read end and reports
completion or an error to the worker.

Passing the pipe file to `os/exec` lets `cmd.Wait()` return when the main
process exits, even if a child still has stdout open. The worker can then
kill that child and finish draining the pipe. If the worker passed the buffer
directly to `os/exec`, `Wait` could block until that child closed stdout.

Each reader tracks its own offset. Under the buffer lock it reads any
available bytes. If it has caught up and the job is still open, it takes
the job's notification channel, creating it if needed, then unlocks and
waits. Other readers that catch up share that channel. The writer appends
under the same lock. If a channel exists, it closes it to wake the waiters
and clears the reference. Readers with a backlog keep reading at their own
pace. On completion the worker publishes the final status and wakes any
waiters. Readers drain the remaining bytes, then receive EOF on success or
an error if capture failed.

Each reader also waits on its own close signal. `Close` wakes a blocked
`Read` and stops further reads even with a backlog. Before its first read,
the job manager's `StreamOutput` handler registers a cancellation callback
on the RPC context that closes its reader. It also closes the reader on
return. The handler sends up to 32 KiB per message outside the buffer lock.
It sends even a single byte as soon as it's available, without waiting for
a full chunk or a newline.

Readers sleep while idle. A job can capture output without allocating a
notification channel until a reader first needs to wait. With many readers
waiting for frequent small writes, wakeups can dominate the work. For higher
throughput, the writer could publish larger immutable chunks of bytes
already available and notify once per chunk. Readers could then copy from a
chunk without holding the lock. A short write would still be published
without waiting for more bytes.

## API

`api/v1/job.proto` defines the four RPCs of `job.v1.JobManager`.

| RPC | Request | Successful response |
| --- | --- | --- |
| `Start` | Command and ordered string arguments | New job ID |
| `Status` | Job ID | ID, owner, command, arguments and state. A finished job also has an exit code or signal. |
| `StreamOutput` | Job ID | Server stream of byte chunks containing combined stdout and stderr |
| `Stop` | Job ID | Empty response once the job has finished |

| Code               | When                                                                 |
| ------------------ | -------------------------------------------------------------------- |
| `InvalidArgument`  | Empty command or job ID; the command can't be executed (`ErrBadCommand`). |
| `NotFound`         | No such job, or the caller may not access it.                         |
| `PermissionDenied` | The verified client certificate has zero or multiple matching user URIs, or its user URI is unknown. |
| `Unavailable`      | The server is shutting down (`ErrShutdown`).                          |
| `DeadlineExceeded`, `Canceled` | The caller's deadline passed or it cancelled, e.g. Stop on a process in D state. |
| `Internal`         | Anything else, e.g. a cgroup write failed. The details go to the server log, not to the client. |

## Security

### Transport and certificates

The CLI and job manager use mutual TLS 1.3 with Go's default cipher suites.
The CLI verifies the server certificate and hostname. The job manager
requires a client certificate signed by its trusted client CA.

Separate local CAs issue server and client certificates. The server
certificate is valid for `localhost` and `127.0.0.1` and has the server-auth
usage. Client certificates have the client-auth usage and carry the user ID
in a URI subject alternative name (SAN), e.g. `urn:jobmanager:user:1`.
`make certs` writes certificates and owner-readable private keys into
`certs/`. The CA keys exist only during generation. Local credentials stay
out of version control.

### Authorization

The job manager keeps two mappings in memory.

| Mapping | Key | Value |
| --- | --- | --- |
| User roles | User URI from the verified client leaf certificate | Account name and role (`user` for `user 1` and `user 2`, `admin` for the administrator) |
| Job owners | Job ID returned by the worker | User URI of the caller who started the job |

The role table is fixed at startup. The job manager requires exactly one URI
SAN in the `urn:jobmanager:user:` namespace and looks up that full URI.
When Start succeeds, it records the caller's URI before returning the job ID.
Status displays the owner's account name. The ownership entry
lasts as long as the job record, including after the job finishes. Restarting
the server clears both the job records and their ownership entries.

| Caller | Start | Status | Read output | Stop |
| --- | --- | --- | --- | --- |
| Ordinary user | Creates a job owned by the caller | Own jobs | Own jobs | Own jobs |
| Admin | Creates a job owned by the admin | Any job | Any job | Any job |

The job manager checks the caller's role for every RPC, including streams.
For Status, StreamOutput and Stop, the job manager also
checks the requested ID before returning job details, opening an output
reader or sending a stop request to the worker.

If `user 2` supplies the ID of a job owned by `user 1`, all three operations
return the same `NotFound` response as an unknown ID. The caller cannot use
the API to confirm the job exists, see its owner or status, read its output
or stop it. All job lookups require an ID. There is no job listing API.

### Job isolation

Each job starts as `nobody`, with no supplementary groups or controlling
terminal. With those credentials it cannot kill the root-owned server or
change its cgroup limits. Executing a privileged program on the host can
change those credentials. Jobs inherit the server environment, so the server
must keep secrets out of it.

All jobs start with the same Unix identity and share the host filesystem,
network and process list. API ownership controls access through gRPC. On the
host, one job can still signal another user's job or access files and pipes
available to their shared identity. Cgroup limits apply per job. The number
of jobs per user is unbounded.

## CLI

```
jobctl [--server ADDR] [--cert FILE] [--key FILE] [--ca FILE] COMMAND

Commands:
  start [--] CMD [ARGS...] start a job and print its ID
  stop JOB_ID              stop a job
  status JOB_ID            print a job's status
  logs JOB_ID              print a job's output from the start, following it
                           until the job ends
```

Defaults: `--server localhost:50051`, `--cert certs/user1.crt`,
`--key certs/user1.key`, `--ca certs/server-ca.crt`.

Commands and arguments must be valid UTF-8. `status` quotes arguments when
needed and escapes control characters for display. `logs` writes raw bytes,
so `jobctl logs ID > out.bin` saves the exact output. CLI errors go to stderr.

## Testing

Run the Go tests with the race detector. Use real child processes for
lifecycle and cgroup tests on a Linux host with root access. Keep pure
library tests and gRPC tests runnable without root.

- **Job lifecycle.** Check a successful exit, a command that cannot start,
  an OOM kill, concurrent Stops and Start racing with shutdown. After a
  successful Stop, verify that even a grandchild that created its own session
  has exited. Leave a job running after a job manager crash and verify that
  the new manager can acquire the lock and terminate the job. While the first
  instance is live, verify that a second job manager fails to start and the
  original job keeps running.
  Run jobs A and B together and verify that B can emit a new line after Stop(A) returns.
- **Resource control.** Verify the process enters the expected cgroup with
  CPU, memory and I/O limits. Failure to set any required disk limit must
  prevent the job from starting. On a disk faster than the limit, have each
  job write and sync its own file on a filesystem with cgroup writeback.
  Check that each job's `io.stat` records the writes and that its sustained
  write rate stays within the limit.
- **Output.** Compare the bytes seen by concurrent, late and slow readers,
  including binary output. Close one reader during a blocked read and another
  with a backlog. Cancel a gRPC stream while its reader waits. Check that
  each call returns promptly and a separate reader still sees every byte.
  Have a job write a binary marker directly to stdout without a newline.
  Keep the job running until a streaming client receives the marker.
  Let the main process exit while a child holds stdout open. Verify the child
  is killed, the bytes it wrote reach the reader and the stream reaches EOF.
- **gRPC and CLI.** Use test certificates to check trusted, missing, expired
  and wrongly signed credentials. Check that a trusted client certificate with
  zero or two user URIs gets `PermissionDenied`, even if its Common Name
  matches a known account. For a job owned by `user 1`, verify that
  `user 2` gets `NotFound` for status, output and stop, just as for a missing
  ID. Verify that the denied Stop leaves the job running and that the owner
  and admin can perform all three operations. Check status formatting. After
  a job writes 5 MiB of binary output and exits, replay it through the CLI
  with default gRPC settings and compare every byte with the original.

## Trade-offs and future work

Keeping the full output in server memory lets a client replay a finished
job from the first byte. The job's memory limit does not cover that buffer.
A job with enough output can exhaust server memory. If the server exits,
all job records and output are lost. For larger outputs, the worker could
append to a file per job and let each reader track its own offset.

The prototype runs on one host. Keeping the service available after a host
failure would require job managers on multiple hosts and shared, durable
job records and output. Processes on the failed host would still be lost.
