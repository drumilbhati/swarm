# Swarm: Setup and Interview Demo

This guide runs Swarm locally and demonstrates resource-aware task execution. Swarm is a Go backend with a terminal client; task workloads run in Docker containers.

## Prerequisites

- Go 1.26 or later
- Docker installed and running (the worker uses the Docker daemon)
- Terminal access to the repository

Check the Go installation and Docker daemon:

```bash
go version
docker info
```

## Run the end-to-end demo

Use separate terminals for the coordinator and worker. The coordinator defaults to port `8080`; these commands explicitly use `8081` to match the worker example.

### 1. Start the coordinator

From the repository root:

```bash
PORT=8081 go run ./cmd/coordinator
```

### 2. Start a worker

In another terminal, from the repository root:

```bash
COORDINATOR_URL=http://localhost:8081 go run ./cmd/worker
```

The worker polls for tasks, reports heartbeats, and executes assigned tasks in Docker. Start additional workers in separate terminals if you want to demonstrate multiple workers; point them at the same coordinator.

### 3. Submit a task with the interactive client

The client reads `COORDINATOR_URL` from the environment or from a `.env` file in the current directory. To configure the repository-root `.env`:

```env
COORDINATOR_URL=http://localhost:8081
```

Then, in another terminal:

```bash
go run ./cmd/client
```

Accept the default prompts to run `echo hello from Swarm` in an Alpine container. The client waits for the task result and prints its output.

### 4. Submit a larger CPU- and memory-intensive task with the interactive client

This workload generates and sorts one million deterministic numbers, then prints summary values and a SHA-256 checksum. Start the client with the same coordinator URL your worker is polling (use `8082` instead if that is your coordinator):

```bash
COORDINATOR_URL=http://localhost:8081 go run ./cmd/client
```

At the prompts:

1. **Task ID:** press Enter to accept the generated ID, or enter a unique one.
2. **Container image:** enter `python:3.12-alpine`.
3. **Command:** enter the following as one line, without adding quotes around the whole command:

   ```text
   python3 -c r=__import__('random').Random(42);h=__import__('hashlib');d=sorted(r.choices(range(10**9),k=1000000));print("count:",len(d),"min:",d[0],"median:",d[len(d)//2],"max:",d[-1],"sha256:",h.sha256(",".join(map(str,d)).encode()).hexdigest())
   ```

4. **Required CPU:** enter `0.5` cores.
5. **Required memory:** enter `134217728` bytes (128 MiB).

The client waits for completion and prints the task output. The command is intentionally a whitespace-free Python expression after `-c`: the interactive client splits the command on whitespace and does not interpret shell quotes. In particular, it uses `__import__` so the Python code does not need the space in an `import` statement. Do not paste the JSON `cmd` array from the `curl` example into this prompt.

### Alternative: submit the task with curl

If you prefer the HTTP API, submit the same workload to the coordinator your worker polls:

```bash
curl -X POST http://localhost:8081/tasks \
  -H "Content-Type: application/json" \
  -d '{
    "id": "sort-benchmark-20261112",
    "image": "python:3.12-alpine",
    "cmd": [
      "python3",
      "-c",
      "import random,hashlib; r=random.Random(42); data=[r.randrange(1000000000) for _ in range(1000000)]; data.sort(); digest=hashlib.sha256(\",\".join(map(str,data)).encode()).hexdigest(); print(\"count:\",len(data),\"min:\",data[0],\"median:\",data[len(data)//2],\"max:\",data[-1],\"sha256:\",digest)"
    ],
    "resource_requirement": {
      "cpu_cores": 0.5,
      "memory_bytes": 134217728
    }
  }'
```

The CPU requirement is in cores; memory is in bytes (here, 128 MiB). The example uses port `8081`; replace it with the port of the coordinator your worker polls. Watch the worker terminal for task execution and completion. Retrieve the result from that same coordinator with:

```bash
curl http://localhost:8081/tasks/sort-benchmark-20261112/result
```

A result request returns `202 Accepted` while the task is pending and `200 OK` with the output when it has completed.

> **Important:** Coordinators currently keep separate in-memory queues and results. Submit a task to the coordinator that the worker polls. For a demo using port `8082`, start a worker with `COORDINATOR_URL=http://localhost:8082` and use port `8082` for task submission and result retrieval as well.

> **Command input note:** The interactive client splits its command prompt on whitespace and does not interpret shell quoting. Use a whitespace-free command after `-c` as shown above, or use `curl` with a JSON `cmd` array for commands with embedded spaces.

## Run the tests

From the repository root:

```bash
go test ./...
```

## Suggested interview walkthrough

1. Explain the flow: client submission → coordinator matching → worker polling → Docker execution → result reporting.
2. Describe how worker-reported CPU and memory headroom is used to select a task.
3. Show the worker logs and the result endpoint for the sorting task.
4. Discuss tradeoffs and next steps, such as persistent task state, task leases/fencing for safe retries, fairness, and reproducible benchmarks.
## Worker CPU and memory budgets

Set explicit scheduling budgets (this example uses 2 CPU cores and 4 GiB):

```sh
WORKER_CPU_CORES=2 WORKER_MEMORY_LIMIT_BYTES=4294967296 go run ./cmd/worker
```

Without explicit budgets, the worker starts with machine CPU count and total
RAM. Linux cgroup v1/v2 memory limits, CPU quotas and CPU sets tighten these
budgets, including visible parent limits. Unlimited cgroups do not impose a
limit. On macOS, explicit budgets and host telemetry apply; the Docker VM's
capacity is not automatically detected.

Each accepted task atomically reserves its requested cores and bytes, including
tasks running in Docker containers outside the worker cgroup. Reservations and
task slots are released when execution succeeds, fails, or is cancelled.
Worker process RSS is also deducted from its memory budget.

Usable worker capacity is the minimum of the remaining reservation budget and
measured system/cgroup headroom. Reservations are not subtracted from measured
headroom again. The default system safety thresholds remain 80% CPU and RAM;
the former process-percentage thresholds are no longer worker budgets.

The coordinator matches against `available_cpu_cores`, `available_memory_bytes`,
and `available_task_slots`. New task requirements are `cpu_cores` and
`memory_bytes`; legacy resource fields remain accepted (the largest corresponding
requirement is used). CPU quantities are cores, never percentage points.
The worker refreshes telemetry before execution and atomically rechecks capacity.
Rejected assignments are returned to their originating coordinator; failed
returns are retried before polling for more work.

Logs distinguish OS-reported machine availability from usable worker capacity.
They show cores, memory in MiB and bytes, and available task slots, every 10 seconds.
Invalid explicit caps fail startup; cgroup read/parse errors prevent polling
with an unreliable budget. Restart both coordinator and workers after updating.

Worker budgets are scheduling caps, not OS resource reservations. Docker applies
each task's requested CPU and memory limits to its container. For a hard aggregate
limit, use an appropriately configured shared cgroup/container environment.
Workers sharing one machine have independent reservation ledgers; these are not
a host-wide resource reservation service. Give each worker a unique `WORKER_ID`
when running multiple workers on the same host.
