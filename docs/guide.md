# kindling: the full guide

> This is the long version of the project README, kept whole when the
> [README](../README.md) was cut down to a quick introduction: why microVMs, the
> architecture, every area of the CLI (golden snapshots, networking, volumes,
> sandboxes, extensions, `kling db`, graphs, copy-on-write disks), performance and
> density, security and operations, with the measured numbers. The rest of
> [`docs/`](README.md) goes deeper into each topic; the published documentation lives
> at [kindling.asccilabs.com](https://kindling.asccilabs.com). In Spanish:
> [`guia.md`](guia.md).

A Firecracker microVM runtime with golden snapshots: machines that wake in
milliseconds from a file on disk, with kernel-level isolation, behind a docker-like CLI
called `kling`. What runs inside is up to you, and `kling` grows through extensions.

> Status: **1.0 — stable: the core, the daemon API and the CLI follow SemVer ([`compatibilidad.md`](compatibilidad.md)), on Linux and macOS.** `kling` manages
> microVMs with networking, golden snapshots, isolation, persistent volumes, layered
> images, events, image builders, a documented daemon API and throwaway sandboxes with
> streaming exec. Hosting MCP servers on demand — the use kindling was born for — and
> multi-tenant sandboxes are **extensions** that live in this same repository
> ([`ext/mcp`](../ext/mcp), [`ext/sandbox`](../ext/sandbox)) and ship in the same release:
> `kling plugin install mcp`. Every binary in a release is compatible with every other.
> See the [CHANGELOG](../CHANGELOG.md) for what each version brought.

**The guest is assumed hostile**: there is no telling what code will end up running
inside. See [SECURITY.md](../SECURITY.md) for the threat model, the barriers in place and
— above all — what is NOT solved yet.

## At a glance

The numbers below are measured, not estimated — the how and where is in the linked
sections. Timings (boot, restore, thaw, concurrency) are not repeated here: the ones that
still stand, with their hardware and method, are in [`benchmarks.md`](benchmarks.md).

| | Measured |
|---|---|
| RAM of a `frozen` machine | **0** — it is a file on disk, not a process |
| Density | **142 microVMs in 3.9 GB** of host RAM |
| 10 instances from one golden snapshot | **+68 MiB** total (12× denser than cold boots) |
| Disk for a service, layered images | **1300 MiB → 433 MiB** for a 7-service fleet |

## Table of contents

<details open>
<summary><b>Expand / collapse</b></summary>

**The idea**
· [Why microVMs and not containers](#why-microvms-and-not-containers)
· [Architecture](#architecture)
· [Measured numbers](#measured-numbers)

**Getting started**
· [Installation](#installation)
· [Quick start](#quick-start)
· [Getting the runtime ready](#getting-the-runtime-ready--kling-up)
· [Connecting to the daemon](#connecting)
· [Configuration](#configuration)
· [On a Mac (Apple Silicon)](#on-a-mac-apple-silicon)

**The CLI**
· [kling](#kling)
· [Golden snapshots](#golden-snapshots)
· [Lifecycle and robustness](#lifecycle-and-robustness)
· [Networking](#networking-one-namespace-per-microvm)

**Sandboxes**
· [Sandboxes for code agents](#sandboxes-for-code-agents)

**Extensions**
· [Extensions: MCP servers and more](#extensions)
· [kling-mcp](#kling-mcp-mcp-servers-on-demand)
· [kling-sandbox](#kling-sandbox-multi-tenant-sandboxes)
· [Writing an extension](#writing-an-extension)

**Storage**
· [Volumes](#volumes-what-outlives-the-microvm)
· [A shared package library](#a-shared-package-library)
· [Sharing a host folder](#sharing-a-host-folder)
· [Small LLMs on demand (VON)](#small-llms-on-demand-von)
· [Chispa: a tiny classifier for small decisions](#chispa-a-tiny-classifier-for-small-decisions)
· [AI gateway](#ai-gateway-many-models-ready-none-running-247)
· [Demo: a smart-home room](#demo-a-smart-home-room-on-serverless-models)
· [A Postgres per microVM: kling db](#a-postgres-per-microvm-kling-db)
· [Graphs: kling graph](#graphs-a-whole-environment-in-one-file)
· [Copy-on-write disks](#copy-on-write-disks)
· [What persists and what does not](#what-persists-and-what-does-not)

**Performance and density**
· [Disk cost](#disk-cost)
· [Layered images](#layered-images-one-base-per-runtime-family)
· [Density](#density-why-the-golden-snapshot-changes-everything)
· [Giving RAM back: squeeze, top, /metrics](#giving-ram-back-squeeze-top-and-metrics)
· [Faster wake-ups](#faster-wake-ups-warm-child--bundle--cpu-ceiling)

**Security**
· [Isolation](#isolation)
· [Egress: none, internet, allowlist](#egress-none-internet-or-an-allowlist-of-domains)
· [Secrets via MMDS](#secrets-that-never-touch-a-snapshot-mmds)
· [Credential proxy](#keys-the-guest-never-sees-the-credential-proxy)

**Operations**
· [Topology report](#topology-report)
· [Memory: real vs cache](#memory-what-is-real-and-what-is-cache)

**Reference**
· [CLI conventions: output, JSON, flags](#cli-conventions-output-json-flags)
· [Exit codes](#exit-codes)
· [Requirements](#requirements)
· [Scripts](#scripts)
· [Documentation map](#documentation-map)
· [Roadmap](#roadmap)

</details>

## Why microVMs and not containers

An MCP server is a 50-100 MB Node or Python process. Putting it inside a microVM does not
save resources compared to a container — it costs more, because every microVM boots its
own kernel.

The reason to do it is a different one: **a local AI running arbitrary open source tooling
is untrusted code**. A container's isolation is a namespace of the shared kernel; a
microVM's is a hypervisor boundary. That is the project's only honest justification, and
it is worth being clear about it before writing another line.

## Architecture

```mermaid
flowchart TD
    A["Your agent<br/>(Claude Code, opencode, a local model…)"] -- "MCP / Streamable HTTP" --> G[gateway]
    G -- link --> E["external server<br/>(outside kindling)"]
    G -- "restores and proxies to :8080/mcp" --> V1["µVM service<br/>bridge → stdio"]
    G --> V2["µVM service<br/>native HTTP"]
    G --> V3["µVM ephemeral<br/>dies at the end"]
    D[daemon] -. "lifecycle · network · snapshots<br/>one network namespace each" .- V1
    D -.- V2
    D -.- V3
```

The **gateway** takes the call, restores the matching snapshot, proxies the request and
reaps the microVM once its TTL expires. Inside the guest it always calls the same place,
`:8080/mcp`, whether the server speaks stdio (with `kling-bridge` translating) or native
Streamable HTTP (with nothing in between).

The **daemon** manages the lifecycle and is the only one that can reach the guests: their
IPs only exist on the host's network. That is why it exposes `POST /machines/{ref}/guest`,
which forwards an HTTP request to the server inside. Without it, `kling mcp import` would
only work by running the CLI on the host itself — over SSH the probe has no route and
times out.

## Measured numbers

Boot, snapshot and restore timings depend on the host and have been re-measured since this
guide's first figures, so they are not quoted here. The current ones, with the hardware and
the script that reproduces each, are in [`docs/benchmarks.md`](benchmarks.md).

**The conclusion that defines the architecture:** a cold boot takes seconds, which makes the one-microVM-per-request
model unworkable. The 125 ms Firecracker advertises assume a trimmed kernel and a minimal
rootfs on bare metal. With snapshot/restore, waking is imperceptible inside a tool call.

Therefore: **every tool boots once, is frozen with the MCP server already listening, and
the gateway restores it on demand.** The snapshot is not an optional optimization; it is
what holds everything else up.

---

# Getting started

## Installation

**Quick option — pre-built binaries (recommended):**

```sh
# macOS / Linux — one line, no dependencies
curl -fsSL https://raw.githubusercontent.com/juan52878911/kindling/main/scripts/install.sh | sh

# With extensions from the same release (MCP servers, sandboxes):
curl -fsSL .../install.sh | sh -s -- --with mcp,sandbox

# A specific version (it installs the latest release by default; on top of an
# existing install it needs --force, or use kling upgrade -tag):
curl -fsSL .../install.sh | sh -s -- --tag v1.0.0

# Custom prefix:
curl -fsSL .../install.sh | sh -s -- --prefix ~/.local
```

Binaries are published on
[Releases](https://github.com/juan52878911/kindling/releases) for **linux/amd64**,
**linux/arm64**, **darwin/amd64** and **darwin/arm64**. Every release ships a
`SHA256SUMS`, and the install script verifies the checksum before moving anything onto
disk. **Windows is not supported** — the code uses POSIX syscalls (`syscall.Kill`,
`Setsid`, `Stat_t`).

**Upgrading — `kling upgrade`:**

```sh
sudo kling upgrade               # Linux: the daemon of kling.service, to the latest release
kling upgrade -tag v1.0.0        # macOS (launchd agent), or a specific release
kling upgrade -dry-run           # download, verify and print the plan
kling upgrade -rollback          # back to the binaries saved by the last upgrade,
                                 # also with the daemon down (it reads its unit)
```

It verifies every binary against the release's `SHA256SUMS`, checks that the new kling
reads the state on disk, backs up the current binaries, restarts the daemon (running
microVMs keep running), checks `/info`, the machines and the templates, and rolls back by
itself if anything fails. Before rolling back it freezes again, through the new daemon,
the machines that were frozen before and that the new one woke up, so the old one never
thaws a memory snapshot older than its disk. Only one upgrade runs at a time on a data
directory. Run it on the daemon's host: with an `ssh://` context it prints the command to
paste there, flags included. On top of an existing install, `install.sh` points here and only
reinstalls with `--force`. Details: [docs/actualizar.md](actualizar.md).

**From source — `make`:**

```sh
make install                              # CLI on your machine
make deploy HOST=ssh://juan@192.168.2.60  # daemon on the host with KVM
```

`make install` picks the first writable directory on your PATH and **does not ask for
sudo**: installing a user tool should not require it. Force it with
`make install PREFIX=/usr/local` if you prefer it system-wide.

`make deploy` builds for `linux/amd64`, copies the binary and the systemd unit, and starts
the service. The unit hands the socket to the user you SSH in as, so you don't have to run
the entire client under sudo. The build is arch-parametric with `GOARCH`: to deploy to an
arm64 host use `make deploy GOARCH=arm64 HOST=ssh://...` (the binary comes out as
`kling-linux-arm64`).

Release cycle details: [`docs/releases.md`](releases.md).

## Quick start

```sh
kling doctor                      # daemon, CLI vs daemon version, extensions, completion: each ✗ with its fix
kling try -- uname -a             # throwaway sandbox: create, run, return its exit code, delete
kling try -image toolchain        # no command: an interactive shell, deleted on exit (-keep keeps it)
kling ai up                       # AI gateway with ./ai.json or ~/.config/kling/ai.json on 127.0.0.1:8080
```

`kling doctor` exits 1 only when something fails (warnings, such as completion not being
loaded, do not count), so it also works in scripts. `kling ai up` prints the URL and a `curl` to try it before it starts
serving. When a command fails, the error comes with a second line, `try: …`, with the
next command to run (`kling doctor`, `kling ps -a`, `kling image ls`…).

A few more everyday commands:

```sh
kling help run                    # just the help for one command
kling logs -f <machine>           # follow the console until it stops running (-raw: escapes as is)
kling template ls | inspect <name> | rm <name>
kling template pool <name> -n 2   # keep 2 awake copies: run -from claims one instead of restoring (off by default; -n 0 turns it off)
kling version                     # CLI and daemon versions (-json)
kling completion install          # writes the completion script and shows the line for your rc
```

## Getting the runtime ready — `kling up`

```sh
kling up        # checks KVM, nftables, the kindling user, artifacts and images
kling status    # one-pass diagnosis: daemon, gateway and the agents it finds
```

`kling up` **prints** the commands that need privileges instead of running them: letting an
installer touch nftables and create system users on its own is asking for trust that does not
need to be asked for. The kernel and the base image ship inside the binary, so there is no
script to run first.

The two silent failures it catches — the ones that cost you an afternoon if they slip
through — are a missing `nft` (microVMs boot with no network) and a missing `kindling` user
(Firecracker ends up running as root).

## Connecting

The same binary is both CLI and daemon. `kling daemon` runs wherever KVM is; the CLI
talks to it over a Unix socket, locally or through SSH:

```sh
export KLING_HOST=ssh://juan@192.168.2.60   # remote daemon
export KLING_HOST=/run/kling.sock           # local daemon
```

**The daemon never listens on a network port.** Controlling microVMs is equivalent to
root on their host: it can mount disks and boot arbitrary kernels. Exposing it over TCP
would repeat the mistake that has cost Docker a decade of compromised servers. For remote
access it uses SSH with the same technique as `docker context`: instead of requiring
socat or nc on the far end, it invokes `kling dial-stdio`, which bridges the SSH pipe to
the local socket.

## Configuration

Named contexts, in the style of `docker context`, so you don't have to carry `KLING_HOST`
around:

```sh
kling context add lab ssh://juan@192.168.2.60 -description "Home Proxmox"
kling context use lab
kling context ls
```

And defaults, so you don't repeat the same options on every `run`:

```sh
kling config set defaults.image min
kling config set defaults.ttl_seconds 600
kling config set gateway.idle 5m
kling config set daemon.vmm hv        # the local daemon's VMM: firecracker (Linux); auto, hv or vz (macOS)
kling config show
```

`daemon.vmm` is read by the daemon running as that user; empty means the platform's
(`auto` on macOS, which picks `hv` when `kling-hv` passes its probe and `vz` otherwise;
`firecracker` on Linux; see [`mac.md`](mac.md)), and it is validated against the machine it
runs on. `KLING_VMM` overrides it with a backend name or a binary path.

The file lives at `~/.config/kling/config.json` — on macOS too: `UserConfigDir()` would
put it under `~/Library/Application Support`, which is right for desktop apps but
surprising for a CLI.

**Precedence:** `-H` > `$KLING_HOST` > active context > `$KLING_SOCKET` > local socket. The flag always
wins, so a one-off invocation doesn't force you to switch contexts.

Shell completion ships with the binary: `source <(kling completion bash)` or
`source <(kling completion zsh)`.

## On a Mac (Apple Silicon)

**Native (v0.9, macOS 14+):** the daemon runs on the Mac itself with the `vz` backend —
one `kling-vz` helper per microVM, speaking Firecracker's API on top of
Virtualization.framework. No root, no Linux VM. The rootless builders (`debian`, `oci`,
`android`, and `kling image import`) run on the Mac; images from the shell builders (`min`,
MCP...) are built on a Linux arm64 host and streamed over with
`kling image copy <name> -from ssh://user@host`. Restores cost ~350 MiB each (no shared
golden memory), and there are no CPU caps or jailer.
Install, launchd agent and limits: [`docs/mac.md`](mac.md).

```sh
make install && make vz && brew install e2fsprogs
kling up -check
kling image copy min -from ssh://user@linux-arm64-host
```

**Inside a Linux VM:** Firecracker does not run natively on macOS. On **M3 or newer** with macOS 15+ it runs
inside an aarch64 Linux VM with nested virtualization — **supported, with limits**: cold
starts are slower under nested KVM (~16 s per new replica vs ~3 s on native Linux, and
there are measured levers to bring that down to ~2.5 s), so it's good for local
development and evaluation, not high-concurrency workloads.

```sh
make deploy-mac HOST=ssh://...   # shortcut: GOARCH=arm64 deploy to the Lima VM
```

The full reproducible recipe — Lima config, nested-virt requirements, and the three
measured levers for faster cold starts (`-bundle`, `-cpu-pct 100`, http-proxy mode) — is
in [`docs/mac-arm64.md`](mac-arm64.md).

---

# The CLI

## kling

> The transcripts below are reproduced verbatim: what you see here is what the tool
> actually outputs.

```
$ kling status -v
endpoint:     ssh://juan@192.168.2.60
daemon:       0.1.0
root:         /var/lib/kindling
KVM:          yes
firecracker:  Firecracker v1.16.1
machines:     7

$ kling run -name mcp-demo
efad9e5f7003  mcp-demo  booted cold in 54 ms

$ kling freeze mcp-demo
efad9e5f7003  frozen  (754 ms, 256 MiB on disk)

$ kling ps
ID             NAME       IMAGE     STATE   CPU/MEM    DISK   EGRESS   AGE   LAST OP
efad9e5f7003   mcp-demo   default   frozen  1/256MiB   81M    none     17s   freeze 754ms, 256MiB

$ kling thaw mcp-demo
efad9e5f7003  running  (22 ms)
```

The **`frozen`** state is what sets kindling apart from a container runtime: the machine is
frozen on disk, burns neither CPU nor RAM, and wakes up in tens of milliseconds.

## Golden snapshots

Freeze a machine once and instantiate N copies that **share its memory**:

```
$ kling save plantilla golden
golden  golden snapshot  (80M of memory)
instantiate with:  kling run -from golden

$ kling run -from golden -name g1
a3f9...  g1  instantiated from golden in 34 ms

$ kling template
NAME     IMAGE     CPU/MEM    MEMORY   DISK   INSTANCES   AGE
golden   default   1/256MiB   80M      80M    10          21s

$ kling events
23:52:20  machine.frozen   mcp-demo  frozen in 754 ms (256 MiB on disk)
23:52:20  machine.thawed   mcp-demo  thawed in 22 ms
```

`kling save` **requires the guest to be serving** before it freezes a golden snapshot
(`-wait`, 2 min by default, like the API). A snapshot taken too early restores in 26 ms and then never
answers — minutes or hours later, with an error that does not mention the commit. If the
guest is not serving, commit refuses and explains the whole chain; `-force` skips the
check, `-replace` swaps an existing snapshot atomically.

By default the snapshot is frozen with a **warm, unbound child process** inside, so the
golden does not pay the runtime's cold start on restore (`node` starting is 300-500 ms of
any wake-up). It roughly triples the snapshot's disk cost — 39 MB → 120 MB on a node
service — so `kling save -warm=false` trades wake-up latency for disk when you host
many services.

## Lifecycle and robustness

```sh
$ kling run -image min -ttl 300 -cpu-pct 25 -egress internet
$ kling logs <ref> -tail 50        # serial console: the only window inside
```

- **`-ttl`** freezes the machine by itself once that time passes. Freeze, not kill: it
  stops costing CPU and RAM, but comes back in milliseconds. It is what makes the model
  serverless.
- **`-cpu-pct`** bounds CPU usage with its own cgroup (50% of a core by default).
- **Reconciliation at startup**: the daemon compares its saved state against the host's
  reality, re-adopts the microVMs that are still alive and cleans up orphaned namespaces
  and cgroups.
- **Continuous watchdog**: every 10 s it checks that whatever claims to be `running` is
  actually running. A machine whose process disappeared moves to `failed` and releases its
  resources.
- **Background loops contain their panics.** Each iteration of the reconciler, the reaper
  and the state persister is wrapped in a `recover()`: a nil-pointer in a background loop
  used to kill the daemon and orphan every microVM.

**Restarting the daemon does not kill the microVMs.** The unit carries `KillMode=process`;
without it systemd drags the whole cgroup down and takes the running machines with it.

### Measured with 8 instances

```
RAM añadida:          113 MiB   (14 MiB por instancia)
conectividad:         9/9
VMM sin privilegios:  9/9
cgroups activos:      9
```

## Networking: one namespace per microVM

```
$ kling topo
kindling  ssh://juan@192.168.2.60
          KVM ok · Firecracker v1.16.1

  host  172.30.0.0/16
   ├─◆ golden           golden snapshot · 82M shared memory
   │  ├── g3             running  172.30.0.18     ⌀   384K  thaw 28ms
   │  ├── g2             running  172.30.0.14     ⌀   384K  thaw 26ms
   │  └── g1             running  172.30.0.10     ⌀   384K  thaw 41ms
   │
   └─◆ (booted cold)
      └── plantilla      running  172.30.0.6      ⌀     8M  boot 46ms

  4 running · 0 frozen · 0 stopped   disk: 9M own + 83M shared
  egress:  ⌀ isolated   → internet (private networks are always blocked)
```

**The problem:** a snapshot records the name of the host's TAP device. If N instances
restore from the same golden snapshot, all N ask for the same TAP and collide. And you
cannot just reassign it: Firecracker does not allow patching `host_dev_name`.

**The solution:** one network namespace per microVM. Inside each one the TAP is always
called `tap0` and the guest always has the same IP, so **one snapshot works for all of
them**. All the differentiation happens on the host, on the far side of a veth:

```
        host                  │  netns kl-<id>          │  microVM
 vh-<id> 172.30.a.b/30 ◄─veth─► vg-<id> 172.30.a.b+1    │
                              │ tap0    172.16.0.1/30   ├─ eth0 172.16.0.2
```

The guest configures itself from the kernel's `ip=` parameter, with no need for networking
tools inside the image. From the host each machine is reachable at its namespace's IP,
which DNATs to the guest.

It is the same approach AWS Lambda uses, and for the same reason.

Each /30 is checked against the host before it is handed out: two daemons on the same
host (the system one and a private one with its own `-root`) never mount the same
subnet. A daemon claims the index in `/run/kindling/net-claims/` and skips any /30 that
already has an address on the host.

---

# Sandboxes for code agents

An agent writes a script and needs to run it without touching your machine. `kling`
gives it a throwaway microVM: it wakes from a snapshot in milliseconds, has no network
unless asked for, streams the output of whatever it is told to run, and destroys itself
when its lifetime runs out.

```sh
kling image toolchain                          # an image with node, npm, python3 and pip
kling sandbox create -image toolchain -name sb  # ~5 s cold
kling cp ./analysis.py sb:/tmp/
kling exec sb -- python3 /tmp/analysis.py       # output arrives as it is produced
kling shell sb                                  # or an interactive terminal inside
kling cp sb:/tmp/result.json .
kling sandbox rm sb
```

`kling sandbox fork sb -n 3` branches a live sandbox into 3 independent copies (pause,
snapshot, restore N times) without disturbing `sb`, which keeps running.

`kling shell sb` opens a real terminal inside, with `vim`, history and Ctrl-C
interrupting what runs inside instead of the session. `kling exec` exits with the remote
exit code, separates stdout from stderr, takes stdin with `-i` and kills the whole
process group on `-timeout`. Prepare a template once
(`kling run -allow-exec`, install what you need, `kling save`) and every sandbox
created with `-from` starts with it already inside, restored from a snapshot (timings: [`benchmarks.md`](benchmarks.md)).

`-ttl` is its lifetime and `-on-ttl` what happens when it runs out: `remove` (the default)
destroys it; `freeze` turns the ttl into idle time, each exec renews it, and the next one
after it ran out wakes the sandbox in ms. `kling sandbox renew sb -ttl 10m` extends it.
The gateway's `kling sbx new` has the opposite default (`freeze`; `-on-ttl remove` to
destroy), because its sandboxes are meant to be idle between an agent's turns.

Exec is **opt-in at boot**: it travels in the kernel command line that only the host
writes, and it is frozen with the memory. A service microVM never has it, and a snapshot
without it cannot become a sandbox. Guide: [`docs/exec-sandbox.md`](exec-sandbox.md).

---

# Extensions

`kling` is the only command you type. What is not part of the microVM core arrives as an
**extension**: an executable called `kling-<name>` that declares which subcommands it
adds. `kling` discovers it, shows it in `kling help` and in shell completion, and hands
over control when you type one of its commands — exit codes, signals and terminal
included. Core commands always win.

The official extensions live in this repository and ship in every release, with the same
version as the core:

```sh
kling plugin install mcp        # MCP servers on demand (brings kling-bridge along)
kling plugin install sandbox    # multi-tenant sandboxes: gateway, templates, prewarmed pool
kling plugin ls                 # what is installed, where from (path + sha256), and its status
kling plugin disable ai         # switch one off without removing it; also for built-ins
kling completion install         # reload completion after installing one
```

`kling plugin install` downloads `kling-<name>-<os>-<arch>` from the release that matches
your `kling`, **verifies it against the release's `SHA256SUMS` before writing it**, checks
its manifest and drops it in `~/.local/share/kling/plugins` (or the first directory of
`$KLING_PLUGIN_PATH`). `@v0.13.0`, `-from https://…` and `-file PATH` pick another source;
`kling plugin rm <name>` removes it. Installing an older version than the installed one
is refused (remove it first to go back); `kling upgrade` does take extensions down to
the core's version. `ai` is a **built-in extension** (`kling ai model`,
`kling ai chispa`, the AI gateway): it lives inside the `kling` binary but is listed,
documented and switched off the same way.

Since 0.14 an extension's commands live **under its name**: `kling mcp add`, `kling mcp
serve`, `kling db up`. Only `connect` (from kling-mcp) and `sbx` (from kling-sandbox,
because `kling sandbox` belongs to the core) are promoted to the top level. The old loose verbs
that warned since 0.18 were removed in 1.0 and exit 2 naming the new command: `kling mcp
add`, `mcp search`, `mcp serve`, `mcp export`, `mcp memory`, `mcp migrate`, `ai model`,
`ai chispa`, `template rm`, `image`, `volume`, `sandbox`, `status -v`, `machine resize`,
`machine squeeze` and `machine secret`. `commit`, `snapshots` and `plugins` stay for good,
silently, as `save`, `template` and `plugin`.

## kling-mcp: MCP servers on demand

Take any open source MCP server — npm or PyPI, stdio or native Streamable HTTP — and turn
it into a service that wakes on demand from a golden snapshot. This is what kindling was
built for; it lives in [`ext/mcp`](../ext/mcp).

```sh
kling plugin install mcp
kling mcp search filesystem
kling mcp add io.github.domdomegg/filesystem-mcp
kling connect -all -install all
```

It brings the catalog, the stdio→HTTP bridge, the gateway with sessions, replicas and
ephemeral mode, the single `_all` entry point, type repair, self-healing and the
connection to your AI agent. The measured numbers above were taken with it. Its guide is
[`ext/mcp/README.md`](../ext/mcp/README.md).

Upgrading from v0.5 or earlier: snapshots, catalogs, health and links are migrated in
place by the daemon; install the extension and every command you used keeps working.

## kling-sandbox: multi-tenant sandboxes

[`ext/sandbox`](../ext/sandbox) puts a gateway in front of `kling sandbox`: tenants with
tokens and quotas, templates, and a pool of prewarmed sandboxes that are claimed in
milliseconds instead of created. It also ships `kindling-operator`, which runs the same
thing from Kubernetes ([`docs/kubernetes.md`](kubernetes.md)).

```sh
kling plugin install sandbox
```

`kling sbx gateway` listens on `127.0.0.1:8090`. Off loopback it refuses to start without
TLS (`-tls-cert`/`-tls-key`, or `sandbox.tls_cert`/`sandbox.tls_key`) or
`-insecure-listen`, which knowingly lets tenant tokens travel in clear (behind a proxy
that terminates TLS). Details in [`ext/sandbox/README.md`](../ext/sandbox/README.md).

## Writing an extension

The ten-minute version is [`docs/extensions.md`](extensions.md), built around
[`examples/hello-extension`](../examples/hello-extension): one `main.go` with
`plugin.Main`, `go build -o ~/.local/share/kling/plugins/kling-hello`, and `kling hello`
works, with its help, completion and config key.

An extension answers `--kling-manifest` with a JSON manifest (name, version, minimum core
version, commands, typed configuration keys, hooks for `kling status` and `kling up`,
systemd units, companion executables) and then receives its commands. It talks to the daemon only through its
HTTP API: snapshot annotations, a key-value store, named image builders and files inside
images are there so extensions never touch the daemon's internals. Go extensions get it
all from `pkg/plugin`, `pkg/api`, `pkg/config`, `pkg/guest` and `pkg/scheduler`.

The protocol is in [`docs/extensions.md`](extensions.md) and the daemon API in
[`docs/api.md`](api.md).

---

# Storage

## Volumes: what outlives the microVM

Each machine's overlay dies with it. A **volume** is the opposite: an ext4 file on the host,
attached as a disk of its own — `vdc` onwards, up to four of them — that persists.

```sh
kling volume create notes -size 2G
kling mcp import notes-mcp -volume notes          # or: kling mcp add <server> ...
kling run -name jottings -volume notes:/data      # or a microVM by hand
kling volume ls
```

```
NAME     LOGICAL   ON DISK   SNAPS   USED BY
notes    2.0G      4.0M      0       notes-a3f9
```

**Why a disk and not a host directory.** The natural request is "mount `~/notes` inside".
It isn't done: Firecracker has no virtio-fs, and more importantly a host directory mounted
read-write hands the guest — which is assumed hostile — a direct channel into the host's
filesystem. That would throw away the very boundary that justifies using microVMs instead of
containers. The file is sparse, so it only takes up what actually gets written.

**A volume is declared at import time, not later.** Firecracker cannot add drives to a
restored VM, so the device has to be present when the golden snapshot is frozen. A service
imported without a volume cannot get one without re-importing, and kling says exactly that
instead of failing inside the guest.

**Who mounts it.** The bridge, not the image's init — so no base image needs rebuilding. The
mountpoints travel on the kernel command line (`kling.volume=/data,/libs:ro`), which means
the same golden snapshot works with different volumes.

**One writer, or many readers.** That is not a policy, it is physics: ext4 does not tolerate
two systems mounting it read-write. Each one caches metadata the other cannot see, and the
result is corruption. Reading is a different matter: if nobody writes, the blocks do not
change. So kling allows **one** exclusive writer **or** as many readers as you like, and
never both at once.

The rule is enforced on the boot path, not only on delete: whoever mounts a volume is as
dangerous as whoever removes it. `kling volume rm` refuses while a microVM has it mounted —
deleting the file underneath would corrupt its filesystem — and a `run` or an `import` that
would break the one-writer rule is turned down the same way, naming the machine that holds
it and, when reading is enough, showing you the `-volume <name>:ro` that would work.

**It survives the machine being killed.** Stopping a microVM means killing the VMM, which
from the guest's point of view is indistinguishable from a power cut. That is why a volume is
formatted **with a journal** — unlike overlays, which are disposable — and why the daemon
asks the guest to flush its cache to disk before killing it. Without the first, the
filesystem is left inconsistent and with nothing to replay; without the second, you lose
exactly what was written last. Every boot is preceded by an `e2fsck -p`, which on a healthy
volume costs milliseconds.

## Snapshots and rollback

A volume can be copied to a named point and brought back to it later: before a migration,
before letting an agent loose on it, before an upgrade of the server that owns it.

```sh
kling volume snapshot notes before-migration     # name optional: UTC time, 20260928-153012
kling volume snapshots notes
kling volume restore notes before-migration      # asks first; -f to skip
kling volume restore notes undo                  # changed your mind: back to what it was
kling volume rm notes@before-migration           # remove one snapshot
```

**Rollback recipe.** Stop (or `kling rm`) whatever mounts the volume, restore, start it again:

```sh
kling volume snapshot notes pre-upgrade
# ... the upgrade goes wrong ...
kling rm notes-a3f9                              # a frozen machine still has it mounted
kling volume restore -f notes pre-upgrade
kling run -name jottings -volume notes:/data
```

**Consistent without freezing the filesystem.** There is no live `fsfreeze` inside the
guest, so the same rule that decides who mounts decides when a copy is safe: a snapshot is
taken only while nobody **writes** (readers are fine, they do not change a block), and a
restore only while nobody uses the volume at all. A frozen machine counts: it still
has the volume mounted, with its ext4 cache inside the frozen memory. While the copy runs,
the volume is reserved the same way a booting machine reserves it, so a `run` that arrives
halfway is turned down with "being snapshotted" or "being restored".

**Restore keeps an undo.** Before overwriting, the current contents go to the reserved
snapshot `undo`, so a wrong restore is undone with another one. Only the last restore is kept
there. Up to 16 snapshots per volume, plus `undo`; the garbage collector never touches them.
`kling volume rm <vol>` refuses while any exist, and `-snapshots` removes them too.

**What a snapshot costs depends on the filesystem under `$KLING_ROOT`.** kling asks for a
block-sharing copy first and says which one it got (`reflink`, `clone` or `copy`):

- **XFS** (created with `reflink=1`, the default since xfsprogs 5.1) and **Btrfs**: `cp
  --reflink` shares the blocks, so the snapshot is instant and costs nothing until the
  volume diverges from it.
- **APFS** (macOS): `cp -c` uses clonefile, same effect.
- **ext4**: there is no reflink, so the snapshot is a full, sparse copy of what is allocated.
  Before one, kling checks it fits: if the copy would eat into the free-disk floor
  (`KLING_MIN_FREE_DISK_MIB`) or the gap to the collector's high mark, it refuses with 507
  instead of filling the disk that every microVM needs.

Snapshots live in `volumes/snapshots/<vol>/`, owned by root with `0700` directories and
`0600` files: the VMM never reads them, so a compromised one cannot rewrite the past you
roll back to. There is no `run -volume notes@snap` yet: restore, then mount.

## Cloning a volume

```sh
kling volume clone notes notes-test              # a new volume that starts as a copy of notes
kling volume clone notes notes-test -copy        # on a filesystem that cannot clone: allow a full copy
```

A clone shares blocks with its source until one of them writes (`FICLONE` on Linux,
`clonefile` on macOS), so on XFS (`reflink=1`), Btrfs, APFS or ZFS 2.2+ with block cloning it
takes milliseconds whatever the size. On ext4 there is nothing to share: the daemon answers
**409** and says why; it never copies unless you pass `-copy` (a full, sparse copy, 1 GiB of
data in 5.7-8.6 s on the ext4 lab disk, the same as a snapshot there). `kling status -v` shows
which directories can clone (`clone:` line), found by really cloning a probe file in each of
`volumes/`, `machines/`, `snapshots/` and `jails/`, not by guessing from the filesystem name.

The rules are those of a snapshot: the source must have no **writer** (a frozen machine
counts), readers are fine, and while the clone runs the source cannot be mounted for writing,
restored or removed, and the destination name is taken. The new volume is published with
`link(2)`, never `rename`, so a volume created under that name meanwhile is not overwritten.
`volume ls` counts shared blocks in both volumes. API: `POST /volumes/{name}/clone`
([api.md](api.md)).

## A shared package library

That is what makes it possible not to duplicate the same dependencies in every image:

```sh
kling volume create libs -size 2G

# the image carrying the installers, once:
kling image toolchain

# populate it INSIDE a single-use microVM, which is destroyed when it finishes:
kling volume populate libs -- npm install --prefix /data --ignore-scripts lodash axios zod
kling volume populate libs -- pip install --target /data requests

# and consume it from as many microVMs as you need:
kling mcp import my-service -volume libs:/libs:ro
kling run -name another -volume libs:/libs:ro
```

The mode travels glued to the mountpoint on the kernel command line (`kling.volume=/libs:ro`),
so the bridge cannot read one without the other. Inside, it is mounted with `MS_RDONLY`
**and** `noload`: without `noload`, ext4 would try to replay the journal at mount time —
which is a write — and several guests doing that at once against the same file is precisely
the corruption read-only mode exists to avoid. The drive is marked read-only in Firecracker
itself as well, so the barrier does not rely on the guest behaving: writing gets `EROFS`.

**Installing is running third-party code**, so `volume populate` does it inside a microVM
with the volume mounted read-write and destroys it when it is done — rather than in a chroot
on the host, which would take that execution outside the very boundary that justifies the
project. The ability to run commands is switched on by the kernel (`kling.exec=1`) and only
the daemon sets it, only for those machines: a service microVM does not even have that route
registered.

### Several volumes in the same microVM

The two natural uses were getting in each other's way: a service wants its own read-write
storage **and** the shared library read-only. `-volume` can be repeated, and the order you
write them in is the order of the disks (`vdc`, `vdd`, …):

```sh
kling mcp import my-service -volume data:/data -volume libs:/libs:ro
```

```
NAME     LOGICAL   ON DISK   SNAPS   USED BY
data     2.0G      97M       0       my-service-1a98a4 (writing)
libs     2.0G      109M      0       my-service-1a98a4, another-one
```

Four is the ceiling, because each one is a disk and disks are named by letter.

**How much a volume trusts the disk (macOS).** By default every guest `fsync` reaches
the physical disk (`F_FULLFSYNC`), and that costs: 300 `fsync` on a volume take
~1.7 s on an M4. A writable volume can ask for less at the end of its `-volume`:

```sh
kling run -name dev -volume data:/data:sync=barrier   # ordering only: ~0.1 s
kling run -name dev -volume cache:/cache:sync=none     # nothing: ~10 ms
```

`barrier` (`F_BARRIERFSYNC`) keeps the order but does not wait for the SSD cache: if
the Mac goes down, the last seconds written can be lost, not the filesystem. **`none`
takes nothing to the disk: if the Mac goes down (power cut, panic), the volume's ext4
can be left broken**; only for development volumes you can throw away. A clean Mac
shutdown loses nothing in any mode. The mode belongs to the machine that asked for it:
it survives `freeze`/`thaw` and `stop`/`start`, but is not stored in a golden (a
replica goes back to `full` unless it asks). It makes no sense read-only and is
rejected. On Linux (Firecracker) it is accepted and ignored: its disks already do not
take guest flushes to the physical disk. Details and numbers in `docs/backend-hv.md`.

**The set of disks is fixed at freeze time.** Firecracker will not add or remove drives on a
restored VM — it only lets you repoint each one at a different file — so changing how many
volumes a service carries means re-importing it, and kling says exactly that instead of
failing inside the guest.

### Packages find themselves

Once everything is mounted, the bridge looks inside each volume
and exports `NODE_PATH` and `PYTHONPATH` to the MCP server:

| What the volume holds | What gets exported |
|---|---|
| `<vol>/node_modules` | `NODE_PATH=<vol>/node_modules` |
| `<vol>/*.dist-info` (`pip install --target`) | `PYTHONPATH=<vol>` |
| `<vol>/lib/python*/site-packages` (`pip install --prefix`) | that path in `PYTHONPATH` |

It is worked out at boot rather than at image build time because the mountpoint is decided at
boot: a `NODE_PATH` baked into the image would start lying the moment you mounted the library
somewhere else. And the directory is checked for existence before being added — an ordinary
data volume does not end up in `PYTHONPATH`, because a `json.py` sitting in it would shadow
the standard library module and the failure would surface nowhere near its cause. Whatever
the image already has installed comes **first**: updating the volume must not silently change
the version a service that already worked is using.

## Sharing a host folder

`-share SRC:DST[:copy|ro|rw]` puts a host folder inside a machine (`kling run` and
`kling sandbox create`, repeatable):

```sh
kling run -image toolchain -share ./repo:/work              # copy: a read-only snapshot
kling -H ssh://lab run -share ./repo:/work                  # ... uploaded from your laptop
sudo kling config set daemon.share_roots /srv/code          # on the daemon host, once
kling run -image toolchain -share /srv/code/app:/src:rw     # live, read-write
```

- **copy** (default): the CLI tars the folder, the daemon checks every entry and builds a
  read-only ext4 attached like a volume. Works with any daemon, local or over SSH; changes
  on your side are not seen afterwards.
- **ro / rw**: the folder *on the daemon host* is served live. The guest agent speaks FUSE
  itself and the daemon serves each operation through `os.Root`, so nothing escapes the
  folder — not `..`, not a symlink. Host edits show up within a second; `ro` is enforced by
  the daemon, not just the mount. It survives `freeze`/`thaw` and daemon restarts, and
  works with `egress none`. Only folders under `daemon.share_roots` (empty by default)
  can be shared live.

The guest cannot create symlinks, hard links or device nodes in a live share
(`npm install --no-bin-links` works), sees everything as owned by root, and a machine with
shares cannot be committed. Live shares go through the guest's network device, capped on
Firecracker at 256 MiB/s per direction (a machine with shares asks for that; others get
`daemon.net_mibps`, 16 MiB/s by default). Design, limits and threat model:
[`docs/compartir.md`](compartir.md).

## Small LLMs on demand (VON)

`kling ai model` serves small instruct models (SmolLM2-360M, Qwen2.5 0.5B and 1.5B; only
Apache-2.0/MIT weights in the default catalog) from microVMs with
llama.cpp's OpenAI-compatible `llama-server`, frozen in a golden snapshot **after** the model is
loaded and warmed:

```sh
kling ai model add von-smol -model smollm2-360m-instruct     # image + golden snapshot, one command
kling run -from von-smol -name smol-1                      # a replica, model already in memory
kling ai model ask smol-1 "What is a microVM?"               # answer + tokens/s
curl http://$(kling inspect smol-1 | jq -r .ip):8000/v1/chat/completions -d '{...}'
```

Weights and llama.cpp are pinned by revision and sha256. On Linux the replicas of one golden
share the weights in the host page cache: four SmolLM2 replicas measured **461 MiB PSS** in
total (sum of RSS 1715 MiB), ~12 MiB per extra replica. On a Mac (`vz`), a replica answers its
first token ~0.8 s after `run -from` and generates ~140 tok/s. Numbers, the nested-lab caveat and
the GPU plan: [`docs/von.md`](von.md).

## Chispa: a tiny classifier for small decisions

`kling ai chispa` trains and serves a linear model (hashed words, bigrams and structured
fields; int16 weights; ~1 MB) for decisions that do not deserve a language model:
classify an event, route an agent request, filter an input. It runs locally, needs no
daemon, answers in 1.5–6 µs with zero allocations, and is bit-identical across
amd64/arm64. Every prediction carries a calibrated probability and a per-class
threshold decision, `confident` or `escalate`, so a gateway can answer with Chispa and
hand the rest to a bigger model.

```sh
kling ai chispa train -data train.jsonl -valid valid.jsonl -o events.chispa
kling ai chispa predict -model events.chispa -text "panic in the parser" -fields '{"service":"api"}'
```

Design and file format: [`docs/chispa.md`](chispa.md). An honest evaluation on 4,304
real commits, including where the thresholds stop holding:
[`docs/CHISPA-EVAL.md`](CHISPA-EVAL.md). Chispa can also run **serverless**, one task per
frozen microVM golden snapshot woken on demand (the same model as VON below):
`kling ai chispa deploy`, measured thaw and throughput numbers in
[`docs/chispa-serverless.md`](chispa-serverless.md).

## AI gateway: many models ready, none running 24/7

`kling ai serve` puts Chispa and VON behind one API, each doing its own job: **Chispa
classifies, routes and filters** (in-process, microseconds), **VON generates**
(summaries, drafts, answers) from replicas that are thawed on the first request,
scaled out under concurrency and frozen again when idle (`pkg/scheduler`).
`POST /v1/classify` and `/v1/decide` return Chispa's label with `escalate: true` when it
is unsure, so the caller decides; `POST /v1/generate` fills a per-task prompt template;
`/v1/chat/completions` and `/v1/models` are OpenAI-compatible, with streaming.
Chaining the two (a **cascade**: VON answers what Chispa doubts) is opt-in per task and
**only enabled when `kling ai eval` shows, on that task's labelled data, that it beats
Chispa alone** (McNemar test, same models and settings); otherwise the gateway refuses it
unless `escalate_force`. It listens on a 0600 Unix socket by default and on TCP only
with `-listen` and a token.

An **intent task** (`"intent"` in the registry) turns a short command into an intent plus
slots with the same layered idea: exact templates, then Chispa and a Chispa-slots tagger,
then a sentence encoder whose layer is gated by `kling ai eval` (McNemar on whole
commands), and escalates the rest. What the domain knows — templates, slot values, which
slots an intent needs — comes from a JSON schema file, or from a Go `intent.Domain` that a
program embedding `internal/aigw` registers. Guide: [`docs/intent.md`](intent.md).

```sh
kling ai serve                                  # registry in ~/.config/kling/ai.json
kling ai test commit-type "fix crash when the cache is cold"
kling ai generate summarize "fix(parser): handle empty input"
kling ai eval commit-type -data test.jsonl -von qwen   # gates escalate_to
```

Measured on commit classification (861 held-out commits), Chispa alone is 0.640 accurate in
6 µs; no cascade reached it — Qwen2.5 0.5B 0.429, 1.5B 0.520, 3B 0.540 — so the gate
refused them all. On a Mac, a warm generation answers in 9 ms, a frozen replica in
~1.5 s. Design, API, numbers and limits: [`docs/ai-gateway.md`](ai-gateway.md).

### Example: CI failure triage

[`examples/ci-triage`](../examples/ci-triage/README.md) is a separate program that
uses the gateway: Chispa scores every line of a failed CI log (~1 µs a line, 25 ms
per log through the gateway) and picks the few that explain the failure; a second
Chispa model names the category; VON (Qwen2.5-1.5B) only reads that ~400-token
chunk when Chispa is unsure; a local page lets a person confirm or correct it and
exports the label for retraining. On 160 held-out LogChunks logs (Travis, CC BY 4.0)
the chunk hits the hand-annotated lines in 70 % of logs vs 54 % for the last 30 lines
and 38 % for an error regex; categories are harder (Chispa 0.52, with VON 0.56, not
significant). On 34 real GitHub Actions failures it only ties the tail of the log
(56 %): a new CI needs its own labels. [`docs/CI-TRIAGE-EVAL.md`](CI-TRIAGE-EVAL.md).

## Demo: a smart-home room on serverless models

[`examples/domotica`](../examples/domotica/README.md) is a separate app that *uses*
kindling: a web page with a simulated room (lights, thermostat, blinds, TV,
speaker, lock, alarm, fan, plug) driven by voice commands as text, in Spanish or
English. Each command goes through the AI gateway — kindling's, embedded by the demo program
with its room domain (`kindling-domotica gateway`), as an intent task: demo templates and the fast
Chispa model answer in-process in microseconds; what they doubt goes to a
sentence encoder and then to a small LLM (Qwen2.5-1.5B with JSON-schema output,
validated against the room's taxonomy), each in a microVM that is thawed by the
command and frozen again when idle. The page shows which layer decided, its
confidence and latency, whether its microVM was thawed (and how long that took),
and every layer's microVMs (awake or frozen, memory). Layer 4 is only enabled
where its eval shows it beats "escalate and do nothing": with the 1.5B model,
on what the fast model is unsure about (31 more MASSIVE commands right, none
acted on out of scope), not on everything (it would act on 1.5 % of the chatter
that is not for the room). Guide: [`docs/demo-domotica.md`](demo-domotica.md).

```sh
make domotica                                         # builds ./kindling-domotica (not installed, not released)
./kindling-domotica gateway -config examples/domotica/ai.json &   # after adapting paths and goldens
./kindling-domotica room                              # http://127.0.0.1:8088/
./kindling-domotica decide "pon la luz del salón en azul"          # layers 1-2 in-process, no daemon
```

## A Postgres per microVM: `kling db`

`kling db` (the `kling-db` extension) gives an agent or a test its own Postgres 16, with
data, in milliseconds. A **copy** is a microVM born from a golden snapshot with Postgres
already warm; each one has its own password, and the agent can be given a read-only role:

```sh
kling db golden -script scripts/db-golden.sh build -template crm-demo pg   # the template, once
kling db up pg -name t1                       # a ready copy with its own password
kling db connect t1 -psql                     # a psql session from the host
kling db fork t1 -n 4                         # 4 copies of t1 as it is now, all or none
kling db branch hook install                  # one copy per git branch, switched on checkout
kling db doctor t1                            # security findings (exit 1 if there are any)
kling db tenant-check t1                      # exercises RLS: each tenant sees only its rows
kling db ask t1 "how many customers per country?"   # a model writes the SQL; you confirm; read-only
kling db ask-web t1                           # the same in a local web page (loopback, one-time URL)
kling db diff t1 t2                           # what changed between two copies: schema and rows, no data
kling db class -n 30 -prefix student pg       # one copy per student; class reset / ls / rm
kling db report add weekly -golden pg -every 1w -question "new customers this week"   # run it from cron
kling db env up shop-app -golden pg           # app + database as a graph (Linux); the app never sees the password
kling db clone -mask mask.yaml -golden shop-masked -password-stdin \
  'postgres://readonly@db.prod.example.com:5432/shop'   # a masked copy of production
```

An agent in **another** microVM can share a copy through the credential proxy
(`kling db attach`; on macOS through the daemon's link broker) and never sees the password.
MariaDB templates work too (`up`, `fork`, `connect`, `rotate`, `doctor`, `audit`:
[docs/mysql.md](mysql.md)), and so do Redis and SQLite for the basics (`up`, `fork`,
`connect`, `reset`, `rm`, `doctor`: [docs/db-engines.md](db-engines.md)), and `kling db doctor -url` checks a Postgres you already
run, over verified TLS by default. Templates, roles, `rehearse`,
`snapshot`/`undo`, `audit` and the rest: [docs/db.md](db.md); natural-language
questions: [docs/db-ask.md](db-ask.md); the frozen Postgres templates:
[docs/db-golden.md](db-golden.md). To point an agent at a database you already run
(Docker, LAN/VPC, Neon, Supabase, RDS —tested against a real RDS), see
[Keys the guest never sees](#keys-the-guest-never-sees-the-credential-proxy) and
[docs/postgres.md](postgres.md).

(These docs are in Spanish.)

## Graphs: a whole environment in one file

`kling graph` brings up an app, a database and a cache as one unit, described in a YAML
or JSON file: named machines plus the **edges** that say who may reach whom. A node
reaches another only through a declared edge (`web` reaches `api` at `api.graph`), and
an edge of kind `credential` puts the Postgres password in through the proxy, so the
node holding the connection never sees it. The whole graph freezes, snapshots at one
consistent instant and forks into N live copies that cannot see each other:

```sh
SHOP_PG_PASS=... kling graph up tienda.yaml       # creates the graph, starts the eager nodes
kling graph ls                                    # state, nodes, edges, generation
kling graph audit tienda -since 10m               # every edge connection, one timeline
kling graph snapshot tienda -name t0              # one template per node, all from the same instant
kling graph fork tienda -n 3                      # 3 new graphs from this instant
kling graph freeze tienda ; kling graph thaw tienda
kling graph rm tienda
```

File format, node fields and limits: [docs/grafos.md](grafos.md); the design:
[docs/grafos-diseno.md](grafos-diseno.md) (both in Spanish).

## Copy-on-write disks

Creating an instance from a golden snapshot (`kling run -from`, `kling sandbox fork`, the
gateway waking a service) used to copy its whole overlay disk. With `daemon.cow` the
overlay is a **reflink clone**: its own file that shares the golden's blocks until one of
the two writes, so the cost of a copy no longer depends on the disk size and each
instance still has an independent disk.

```sh
kling config set daemon.cow auto            # auto (default) | reflink-store | off
sudo systemctl restart kling                # read when the daemon starts
kling status -v                             # the mode in use, on the "disk clones" line
```

`auto` uses native reflink when the data root is XFS or Btrfs, falls back to a store of
its own (loop-mounted XFS) when the host can have one, and to the plain copy otherwise,
with a warning in the log and in `kling doctor`. Modes, sizing and measurements:
[docs/cow.md](cow.md) (Spanish).

## What persists and what does not

Worth being clear about, because it is not obvious:

| | Survives |
|---|---|
| State of an **ephemeral** service | nothing: the microVM dies after every action |
| State of a **persistent** service | freezes and thaws of ITS instance |
| | but **not** that instance being deleted |
| Disk of a persistent service, **between sessions** | shared: the next session sees what the last one wrote |
| | unless the service isolates sessions (`isolation session`): each has its own disk, gone when the session ends |
| A **volume** | everything: stop, rm, re-import — it is a journaled ext4 on the host |
| Base image and golden snapshot | everything: they are files on the host |

A persistent service keeps its contents for as long as its instance lives; the instance
freezes when idle and comes back intact. But if that instance is deleted — manual cleanup,
`kling rm`, reinstalling the service — the state in its **overlay** goes with it.

**Sessions of a persistent service share that overlay.** Each MCP session gets its own
server process, so memory is per session, but they all write to the same disk: a file one
session leaves in `/tmp` or in the server's data directory is there for the next one. That
is what a service like `memory` wants (its graph belongs to everyone), and it is the
default. For a service used by clients that must not see each other, give **each session
its own microVM**:

```sh
kling mcp isolation notes session     # or: kling mcp import notes ... -isolation session
```

Each new session is restored from the golden snapshot with its own overlay (measured on the
x86 lab: ~10 MiB of RAM and 0.3 MiB of disk while awake, and a first `initialize` of 70 ms
against 765 ms for a new session on an instance already awake). It freezes with the session
inside and comes back to the same machine. Closing the session, leaving it unused for
`-session-ttl` (30 min) or stopping the gateway destroys the machine and its overlay.
Volumes stay shared on purpose, so a service with a read-write volume cannot isolate
sessions: a volume has a single writer. Design, costs and limits:
[`docs/aislamiento-por-sesion.md`](aislamiento-por-sesion.md).

For data that must survive everything, give the service a [volume](#volumes-what-outlives-the-microvm)
at import time, or point the tools at a [linked memory service](../ext/mcp/README.md#bring-your-own-memory-service)
shared across all of them.

---

# Performance and density

## Disk cost

The base image **is not copied**: it is mounted read-only and shared by every microVM.
Each machine only carries its own sparse overlay, mounted with overlayfs by
`/sbin/overlay-init` inside the guest.

| | |
|---|---|
| Base image `min` (Alpine), shared | **17 MB**, once |
| Base image `default` (Ubuntu), shared | 386 MB |
| Per running machine | **~0.4 MB** (8 MB before the inode tables were zeroed at format time) |
| Per `frozen` machine, `min` image | **~35 MB** |
| Per `frozen` machine, `default` image | ~82 MB |

Before overlays, every machine copied the full 800 MB: three machines cost 2.4 GB, now
they cost 386 MB + 25 MB.

**A `frozen` machine consumes no RAM.** `freeze` kills the Firecracker process; what remains
is a file. Its cost is disk, not memory.

Firecracker dumps the entire memory when freezing, but most of it is zeroed pages.
kindling punches them out (what `fallocate --dig-holes` does): the kernel returns zeros when
reading a hole, which is exactly what was there, so the restore never notices.

**256 MB → 81 MB, and `thaw` still takes milliseconds.**

### What drives that cost

Two measurements that should guide any future optimization:

| Allocated RAM | Frozen cost |
|---|---|
| 512 MiB | 86 MB |
| 256 MiB | 81 MB |
| 96 MiB | 80 MB |

**Allocating more RAM is nearly free** once the file is sparse: what gets stored is the
real working set, not the reserved RAM. Lowering `-mem` is not the lever.

The lever is what boots inside:

| Guest | Frozen cost |
|---|---|
| Ubuntu 24.04 + systemd | 82 MB |
| Alpine without systemd (`min` image) | **35 MB** |

Nearly half the cost was Ubuntu userspace that an ephemeral tool never touches.
`scripts/70-build-minimal-image.sh` builds the `min` image: Alpine with
`/sbin/overlay-init` and no service manager, booting straight into `/entrypoint`.

## Layered images: one base per runtime family

A monolithic service image copies the whole base — and for a node service, ~130 MiB of it
is nodejs+npm repeated identically in every image. Layered images split that: **a shared
read-only base per runtime family + a small read-only service layer (only the delta) + the
per-machine overlay that already existed** — the same model OCI images use, built with
overlayfs whiteouts.

```sh
sudo BRIDGE=<path> ./scripts/70-build-minimal-image.sh node     # base with nodejs+npm
sudo BRIDGE=<path> ./scripts/70-build-minimal-image.sh python   # base with python3+pip

kling mcp add <server>              # picks the 'node'/'python' base automatically
kling mcp add <server> -base min    # forces the minimal base (monolithic-style layer)
```

The real fleet, re-imported in layers over the `node` base:

| service | before | after |
|---|---|---|
| context7 | 129 MiB | 39 MiB |
| everything | 134 MiB | 39 MiB |
| fetch | 164 MiB | 77 MiB |
| filesystem-mcp | 135 MiB | 36 MiB |
| memory | 139 MiB | 37 MiB |
| sequentialthinking | 128 MiB | 38 MiB |
| wikipedia-mcp-server | 471 MiB | 54 MiB |
| **total** | **1300 MiB** | **320 MiB** + 113 shared base |

**67% less disk**, identical catalogs, boot and thaw unchanged. The bridge is baked into
the base, so updating it is **one** file (`kling mcp refresh-bridge min`) instead of N. The
full design, measurements and gotchas: [`docs/three-layers.md`](three-layers.md).

`kling image ls` shows the `BASE` column and counts each base once in the total;
`kling image rm` refuses to remove an image that is the base of another layer, backs a
golden snapshot, or has a live machine.

## Density: why the golden snapshot changes everything

A golden snapshot is an artifact **of an image, not of a machine**: you freeze once and N
instances restore from the same file. Because Firecracker **maps** it instead of reserving
anonymous memory, the kernel shares those pages across every instance and each one only
pays for what it writes.

Measured by instantiating one at a time and watching system RAM:

| | 10 from a golden snapshot | 10 cold-booted |
|---|---|---|
| Total RAM added | **+68 MiB** | +824 MiB |
| Per machine | **6.8 MiB** | 82 MiB |
| Time per machine | restore (milliseconds) | a full boot (seconds) |

**12x the density.** The proof that pages are shared is in the gap between two numbers: the
sum of RSS across the ten processes came to 258 MiB, but system RAM only rose by 68 MiB.
The 190 MiB difference is shared pages that each process counts as its own.

Pushed further in a stress test on a 4 GB host: **142 concurrent microVMs in 3.9 GB**,
with free memory flat while total PSS grew — and a deterministic, explained refusal at
143 instead of an OOM. Details in [`docs/auditoria-estabilidad-2026-08.md`](auditoria-estabilidad-2026-08.md).

If density is what you are after, there is also an opt-in host-side lever: **zram**
(compressed swap in RAM) for the anonymous pages that diverge between copies — measured
guidance in [`docs/densidad-zram.md`](densidad-zram.md).

## Giving RAM back: squeeze, top and /metrics

```sh
kling top                # PSS per microVM and for the host; -watch 2s to refresh
kling machine squeeze <ref>...   # balloon: reclaims the guest's free memory for the host
```

`kling top` reports **PSS**, not RSS — with copy-on-write instances, RSS counts the same
shared page N times and overstates usage wildly. The gateway also exposes `/metrics`
with the same accounting, including the shared `mem.file`.

`kling machine squeeze` inflates the balloon device inside a running guest so the pages it is not
actually using go back to the host — useful after a service's startup spike, when its
steady state is much smaller than its peak. The daemon also does it on its own before
refusing a new machine for lack of memory.

On Firecracker, a cold-booted machine whose image declares a ready probe does it once on
its own when the probe passes: it inflates the balloon to everything available and
deflates it, so the boot-time page cache goes back to the host. Measured in the lab
(512 MiB): Postgres at rest from 167 to 89 MiB RSS (99 MiB after 30 s), nginx from 65 to
60 MiB. `KLING_SQUEEZE_ON_READY=0` turns it off. The balloon also asks for free page
reporting (Firecracker 1.14+, guest kernel with `CONFIG_PAGE_REPORTING`): what the guest
frees goes back to the host without a squeeze; `KLING_FREE_PAGE_REPORTING=0` turns it off.

After two minutes idle, the daemon asks the guest to drop its page cache, and reporting
returns those pages to the host (Postgres, 256 MiB: 83 to 37 MiB of its own memory). If the
host's swap is zram, the rest goes there too. `kling config set daemon.idle_reclaim on` uses
any swap, `off` disables both; `KLING_IDLE_RECLAIM_AFTER` changes the two minutes. Images
from an older kling need `kling image refresh` first. A machine with little traffic on a
published port counts as idle too.

On Linux with the jailer, the daemon keeps one empty VMM ready for the next machine (about
2 MiB; closed after two minutes without use). `KLING_SPARE_VMM=0` turns it off.
`KLING_THAW_SPARE=1` does the same for each frozen machine, up to 16
(`KLING_THAW_SPARE_MAX`): a thaw takes about 2 ms less, for about 2 MiB each. It is off by
default.

```sh
kling run -image toolchain -mem 512 -mem-max 2048 -name job
kling machine resize job -mem 1536   # up or down, without restarting
```

Firecracker cannot add memory to a running VM, so elasticity works the other way round:
the machine boots with the ceiling and the balloon holds back the difference. Measured in
the lab, the guest's available memory went from 399 to 1,398 MiB and back down to 270 MiB
without a restart.

## Faster wake-ups: warm child · bundle · CPU ceiling

Three measured levers, from the v0.3–v0.4 performance work:

- **The warm child** (default, [see commit](#golden-snapshots)): the golden freezes with
  the runtime already started. The wake-up and a concurrent burst of calls get much
  cheaper (figures: [`benchmarks.md`](benchmarks.md)).
- **The integrity verdict is remembered.** A golden is immutable once frozen; hashing its
  512 MiB overlay on every instantiation was 67% of the wake-up. It is verified once per
  daemon lifetime (and re-verified if size or mtime change).
- **On Mac/arm64**: `kling mcp add -bundle` (esbuild, 1205 files → 1) and
  `kling mcp import -cpu-pct 100` compound to take a cold `initialize` from ~16 s to
  ~2.5 s. The breakdown is in [`docs/mac-arm64.md`](mac-arm64.md).

For popular services, `kling mcp serve -keepwarm N` keeps the primary instance of the N
most-used persistent services warm, taking the cold start off the critical path entirely.

---

# Security

The guest is third-party code: assume it is hostile. The full threat model — including
**what is not solved** — is in [SECURITY.md](../SECURITY.md).

## Isolation

| Barrier | How |
|---|---|
| Daemon unreachable over the network | Unix socket only; remote access exclusively over SSH |
| Unprivileged VMM | `setpriv` to a service user: **CapEff 0**, `no_new_privs`, only the `kvm` group |
| No LAN access | Egress `none` by default; with `internet`, private networks stay blocked |
| No degrading the neighbours | 128 MiB/s of disk and 16 MiB/s of network per machine (`daemon.net_mibps` or `KLING_NET_MIBPS`, up to 10240; 256 for a machine with shares; Firecracker only, read on each cold boot without restarting the daemon, and a template's copies keep the limit frozen in it); CPU cgroup per machine; cap of 256 |
| No repeated keys | virtio-rng + `CONFIG_VMGENID`: the guest reseeds on restore |
| No secrets in snapshots | secrets are injected via MMDS (shared by every session of the machine), into the live machine only |

Verified **from inside the guest**, which is the only measurement that counts:

```
RESULT 192.168.2.100:   BLOCKED        (Proxmox host)
RESULT 192.168.2.1:     BLOCKED        (home router)
RESULT 10.10.10.1:      BLOCKED        (WireGuard tunnel)
RESULT 169.254.169.254: BLOCKED        (cloud metadata)
RESULT 1.1.1.1:         REACHABLE
```

## Egress: none, internet, or an allowlist of domains

```sh
kling run -egress none                          # default: answers its caller, initiates nothing
kling run -egress internet                      # out to the internet, never to private ranges
kling run -egress allowlist -allow api.github.com,pypi.org
```

The third mode is **fail-closed**: only the declared domains get out, resolved
dynamically (DNS → ipset), and everything else — including all private ranges — stays
blocked. An unknown egress value is an **error**, not a fall-through to the most
permissive mode. The policy travels with the service's snapshot, so a healed or
re-imported service keeps it.

Each domain also allows all its subdomains (`github.com` lets `api.github.com` through),
so there are no wildcards: `*.github.com` is an error that says what to write instead. IP
addresses are rejected too (what opens is what DNS resolves), and so are non-ASCII names
not written in punycode (`xn--...`). Such entries used to be accepted and never matched,
so the guest got `REFUSED` with no hint; `run`, `sandbox` and `graph up` now reject them.
A bare top-level domain (`com`) opens everything under it. On Linux, the IPs the daemon
seeds at start expire within an hour at most, like the ones learned from DNS: an IP that no longer
belongs to the domain doesn't stay open forever.

### Linux with Docker: the FORWARD policy

kindling only **adds** `DROP` rules to the host's `FORWARD` chain (the private-range
barriers); everything else the machines send falls through to that chain's policy. Docker
sets it to `DROP` when it starts, and then machines with `-egress internet` or `allowlist`
boot, answer `exec` (that goes through `INPUT`) and reach nothing, with no error. `kling
doctor` and `kling up -check` detect it (the `FORWARD policy` line; reading the rules
needs root) and the daemon logs it once at startup. The fix, with the daemon already
running so it lands **after** its barriers:

```sh
sudo iptables -A FORWARD -i vh-+ -s 172.30.0.0/16 -j ACCEPT
sudo iptables -A FORWARD -o vh-+ -d 172.30.0.0/16 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
```

Persist them with your distro's tool (`iptables-persistent`, firewalld…). Don't set the
policy to `ACCEPT`: that also opens forwarding for Docker's networks.

Alternatively, start the daemon with `KLING_FORWARD_CHAIN=1`: it keeps its barriers and those
two `ACCEPT` rules in its own `KINDLING-FWD` chain, jumped to from the top of `FORWARD`, and
puts it back if a firewall reload empties it.

The `allowlist` egress also needs `ipset` on the host; without it the daemon warns at
startup and `kling egress set -egress allowlist` fails.

## Secrets that never touch a snapshot: MMDS

A frozen snapshot is a file on disk that outlives the machine — the wrong place for an
API key. Secrets are injected into the **live** microVM through Firecracker's MMDS
(microVM metadata service):

```sh
kling machine secret <ref> -f store.json     # or pipe the JSON through stdin
```

The store carries **common variables only**; they are shared with all sessions. A machine
that has received secrets **can no longer be frozen** — that is enforced, not advised —
so no secret ever ends up inside a snapshot file.

**Per-session secrets are deprecated** (the session ID is chosen inside the guest, so all
sessions would see all secrets). Use **template credentials** instead for shared secrets,
or use the **credential proxy** for key isolation.

What MMDS does not prevent: the code inside **reads** the secret (the MCP server runs as
root in its microVM) and can send it out through an allowed domain. For an API key there
is something better.

## Keys the guest never sees: the credential proxy

Isolating the process does not limit what it does with the key you hand it. With
`-egress allowlist`, the key can stay in the daemon:

```sh
kling run -image toolchain -name payments -egress allowlist -allow example.org
kling machine credential payments -domain api.stripe.com -env STRIPE_API_KEY -f key.txt
```

The guest gets a **placeholder** (`kling-cred-…`) in `STRIPE_API_KEY`, not the key. Its
resolver answers `api.stripe.com` with the IP of a proxy on the host; the SDK talks to
`http://api.stripe.com` (no TLS up to the proxy, over the local veth) and the proxy swaps
the placeholder for the key — in headers (inside `Authorization: Basic` too), in the query
string and in request bodies of any size, streamed or not —, goes out over HTTPS verifying
the certificate, and strips the key from any echo in the response. No MITM: the guest
trusts no CA of ours. A body that is still under 1 MiB after the swap goes out with its
`Content-Length` from memory. A bigger one goes out chunked if the guest sent it chunked
(there's no length to promise either way); if the guest declared a `Content-Length`, it
is spooled to a private temp file instead and forwarded with that file's exact
`Content-Length`, since some API providers reject a chunked upload.

The key can also be limited to the requests it is meant for. `-allow-request` (repeatable)
takes `METHOD /path`; `*` matches within one path segment and a final `/**` matches any
rest. Anything else sent to that domain gets a 403 from the proxy, before the body is read
or a connection to the provider is opened:

```sh
kling machine credential payments -domain api.stripe.com -env STRIPE_API_KEY -f key.txt \
  -allow-request 'GET /v1/balance' -allow-request 'GET /v1/charges/*'
```

The method must match exactly (`GET` does not cover `HEAD`). The path is compared after
decoding and `path.Clean`, so `/v1/../admin` is `/admin`. The provider then receives that
cleaned path, the one that was checked. The query is not compared, and an entry cannot
pin query parameters. With no `-allow-request`, every request to the domain is allowed, as
before. The list belongs to the key: when you rotate a key, pass `-allow-request` again, or
the new key has no restrictions (the CLI prints which one applies). `kling template
credential` takes the same flag.

With `-allow-request` the proxy also strips the headers some providers (or the framework they
run on) honour to change the method or the path: `X-HTTP-Method-Override`, `X-HTTP-Method`,
`X-Method-Override`, `X-Original-URL`, `X-Original-Method` and `X-Rewrite-URL`. What was
checked is the request line; with them the provider would run another operation.

With `-allow-request` in place, a request whose **raw** path is ambiguous — an encoded
slash or dot (`%2F`, `%5C`, `%2E`), a literal backslash, a double slash, a `;`-style path
parameter, or a `.`/`..` segment before decoding — gets a 403 without being normalized and
compared: a provider is free to read that raw path differently than `path.Clean` does, and
guessing wrong would sign a request for a path that was never actually checked. Without
`-allow-request` this check does not run.

Streams can run long. The proxy has no total deadline, only three limits: 60 s for the
response headers, 120 s of **inactivity** (renewed by every byte in either direction), and
a hard ceiling of 15 min per request. An LLM streaming SSE for five minutes gets through.
A stalled one, or a guest dripping bytes to hold a slot, is cut off and sees an error, not
a response that looks complete.

A Docker image with a supervised service (Hindsight, an API) reads its environment once,
at boot. The placeholder enters the machine's environment on every `kling start`, so with
the service already running it is enough to stop and start the machine after adding the
credential (`kling stop` and `kling start`, with the usual `-e`: the credential's variable
is not needed).

```sh
kling run -image hindsight -name memory -egress allowlist -allow api.minimax.io -e ...
kling machine credential memory -domain api.minimax.io -env HINDSIGHT_API_LLM_API_KEY -f key.txt \
  -allow-request 'POST /v1/chat/completions'
kling stop memory && kling start memory -e ...     # the service boots with the placeholder
```

The placeholder is not a secret: the capability is being inside that machine's network,
not knowing the string. So a machine with credentials **can be frozen**, wakes up with
them, and they survive a daemon restart — they live encrypted in the machine's directory
(AES-256-GCM, key derived from the host-only `secrets/snapshot.key`), never in
`state.json`, events or a snapshot. Repeating `-env` with a new key rotates it; the
placeholder stays, so the running process needs no restart.

Every request through the proxy, and every refusal, is logged per machine (0600, rotated
at 4 MiB keeping 3 generations — `daemon.credaudit_max_mib`, `daemon.credaudit_generations` or
`KLING_CREDAUDIT=MIB:GENS`; on Linux in `<root>/audit/<id>.jsonl`, out of the VMM's reach; on macOS in the
directory of the machine's credential proxy, `credproxy/credaudit.jsonl`, where the VMM can't write):

```sh
kling machine audit payments            # TIME METHOD HOST PATH STATUS CREDS MS RESULT
kling machine audit payments -denied -since 1h
kling machine audit payments -f -json   # follow, one JSON record per line
```

It records the method, host, status, which credentials were swapped in, bytes and
duration, and whether policy denied it. It never records the key, the placeholder,
headers, bodies or the query string (only whether there was one), and the path is masked:
a segment holding a placeholder or any form of a key becomes `:cred`, a long opaque
identifier `:tok`. It works on running, frozen and stopped machines.

For an MCP service nobody is there to hand a key to each replica the gateway wakes.
Tie it to the template instead: every instance born from it gets its own placeholder
at start, before the first session (the bridge reads MMDS when it spawns a session).
If the machine you saved already had a credential for that variable, its copies keep
that placeholder instead: a process alive in the template read it at boot and still
holds it (each copy's proxy has its own key, so sharing a placeholder shares nothing):

```sh
kling mcp import stripe -egress allowlist -allow api.stripe.com
kling template credential stripe -domain api.stripe.com -env STRIPE_API_KEY -f key.txt
```

Re-importing (`kling mcp import -force`, `kling mcp heal`) or `commit -replace` keeps them;
`kling template rm` deletes them with the template, so a new one with the same name starts
without credentials.

The same works for a **Postgres password**. The guest connects in plain text to the
database's host name with the placeholder as its password; the proxy logs in to the real
server with the real password over verified TLS (SCRAM-SHA-256, `-PLUS` when offered):

```sh
kling machine credential payments -type postgres -domain db.example.com -user app \
  -database appdb -env PGPASSWORD -f db-password.txt     # -ca-file ca.pem for a private CA
# inside: psql "host=db.example.com user=app dbname=appdb sslmode=prefer"
```

The role and database are pinned to the credential and nothing in the data stream is
rewritten. The proxy does not look at SQL, so the role's own grants are the limit. A
database on a private IP is refused unless you pin it yourself: `-upstream
127.0.0.1:5432` for a Docker database on the same host, or a LAN/VPC address, with
`-upstream-tls disable` (SCRAM-SHA-256 only) when it has no TLS. Recipes in
[docs/postgres.md](postgres.md); the security model in SECURITY.md §7. MySQL and
MariaDB work the same way with `-type mysql`: [docs/mysql.md](mysql.md).

Need a throwaway database per test or agent instead? `kling db up <template>` gives a
ready Postgres copy per microVM with its own password: [docs/db.md](db.md).

Measured in the lab with a "compromised" server running as root inside:

| What it tries | With MMDS | With the proxy |
|---|---|---|
| Read the key | reads it | only sees the placeholder |
| Use it against its domain | yes | yes, through the proxy |
| Direct HTTPS to the domain, bypassing the proxy | — | blocked |
| Get the key back in a response echo | yes | no, it arrives redacted |
| Use the proxy for another domain | — | 403 |

The proxy adds no latency: 90 ms median per request vs 363 ms over direct HTTPS with a
client that opens one TLS connection per request (the proxy reuses its own). What it does
not prevent: the guest can still **use** the key against its domain; that is bounded by
the key itself (restricted, read-only, spending limits). Echo redaction is defence in
depth (serious providers never return the credential); a response in an encoding the
proxy cannot inspect (brotli, deflate) is refused with 502.

On macOS (vz backend) it works the same from the guest's side: each machine's
`kling-vz` serves the proxy and the DNS diversion on its gateway (172.16.0.1) inside its
own user-space network. The difference is where the key lives: the daemon hands it to
that machine's `kling-vz` (same user, over its 0600 API socket), so it sits in the
process that also handles the guest's network traffic, not in a separate daemon. See
SECURITY.md, section 7, for what that trade-off means.

---

# Operations

## Topology report

```sh
kling mcp export -o topology.html
```

Self-contained: no CDN, no remote fonts, no requests when you open it — it describes a
homelab's topology and has no business telling anyone about it. It is generated on **your**
machine, not on the daemon.

It is the same tree as always — the host on the left, its services in a column, the
instances on the right — but navigable: every box with children opens and closes, and
whichever one you pick is detailed below.

```
                        ┌ eco ──────────┐
                        │ 2 tools       │  no instances · ~250 ms
                        └───────────────┘
                        ┌ engram ───────┐
                        │ 11 tools      │  doesn't run here
 ┌ host ────────────┐   └───────────────┘
 │ ssh://…2.60    − ├───┌ filesystem ───┐   ┌ fs-66e51d ────┐
 └──────────────────┘   │ 14 tools      ├───┤ 244f32b7      │  172.30.0.54 · thawed on demand
                        └───────────────┘   └───────────────┘
```

The border tells you the state: green serving, amber asleep, dotted grey ready but with no
instance, blue external. A dotted service is not broken — it appears on its own as soon as
someone calls it, and the grey annotation on the right says how much that will cost.

### Four views of the same system

| view | what it shows |
|---|---|
| **Topology** | the host, its services and the live instances of each one |
| **Layers** | what a call goes through: gateway → aggregator → microVM → kernel, rootfs, overlay, bridge → MCP server |
| **MCP** | the full catalog: every service with its tools, marking which ones write |
| **Network** | who can reach the internet and who is isolated, namespace by namespace |

### Drill down

Clicking a box opens it. If you want to go all the way down a level, the panel offers
**Drill down**: that node becomes the root and a breadcrumb appears to get back.

```
catalog › filesystem
```

The bottom panel changes with whatever you select: the node's data, the step-by-step flow
of a call to that service, and — if it writes anything — where what it writes ends up.

Nodes are grouped by the `service` label, and failing that by their source snapshot: two
machines from the same snapshot share memory and belong together even if nobody labelled
them.

```sh
kling run -from eco -service eco -label tier=prod
```

```
Watch what it writes
Writes via create_directory, edit_file, move_file, write_file.
Lives as long as the instance does → save it to engram.
```

That warning — "watch what it writes; it lives only as long as the instance does, so put it
in engram" — is the rule that causes the most confusion: a microVM's overlay dies with it. If a
tool needs to persist a file, a row in a database or anything else, the right destination
is a [volume](#volumes-what-outlives-the-microvm) or the linked memory service, not the
guest's overlay. The Layers view marks it on the `overlay propio` node itself.

## Memory: what is real and what is cache

After many freeze and thaw cycles, the hypervisor may show the lab VM at 80% memory. Almost
all of it is **disk cache**, not real usage:

```
Cached:      2.9 GiB    ← what you see in the panel
AnonPages:   273 MiB    ← process memory, the real number
```

You can check by dropping it: the cache falls from 3,098 to 178 MiB, usage settles at
~600 MiB and the microVMs keep responding. It is reclaimable memory; the kernel releases it
under pressure.

Two things help:

- **`qemu-guest-agent` in the lab VM.** Without it, the hypervisor cannot tell usage from
  cache and reports everything the guest has ever touched. With it, the panel went from
  3.26 GiB to 961 MiB for the same real state.
- **kindling drops the page cache of the memory file after freezing.** That file is written
  in full and read back to punch holes in it, and then nobody touches it until someone
  thaws that particular machine. It brought the accumulation down from ~150 MiB to ~54 MiB
  per cycle.

**Golden** snapshots are deliberately not dropped: there the cache is precisely what lets N
instances share pages.

---

# Reference

## CLI conventions: output, JSON, flags

`kling` is written to be driven by people and by programs (scripts, CI, AI agents) with
the same commands. These rules hold for every core command and are checked by
`TestConvencionCLI` (`cmd/kling/convencion_test.go`); the `-json` shapes are fixed in
[`cmd/kling/testdata/contrato/json.txt`](../cmd/kling/testdata/contrato/json.txt).

**stdout is data, stderr is everything else.** A table, an id or a JSON document goes to
stdout; progress (`checking the guest is serving...`), notes, warnings (`! m1: on hold`,
`NOTE: $KLING_HOST ...`), the `next:` line and errors go to stderr. `kling ps -q | xargs
kling rm` and `kling ps -json | jq` see only rows.

**`-json`.** Every listing (`ps`, `image ls`, `template ls`, `volume ls`, `graph ls`,
`sandbox ls`, `context ls`, `plugin ls`, `status`, `version`, `top`, `events`, `doctor`)
and every command that changes something (`run`, `save`, `freeze`, `thaw`, `pause`,
`stop`, `rm`, `start`, `cp`, `machine squeeze|resize|secret|credential`) takes `-json`, a
plain boolean flag. A command that acts on several refs prints one JSON line per ref
(JSON Lines). What each one prints:

| Command | JSON |
|---|---|
| `run`, `freeze`, `thaw`, `pause`, `stop`, `start`, `machine resize\|secret\|credential` | the machine, as `kling inspect` shows it |
| `rm` | `{"id", "name", "state": "removed"}` |
| `save` | the template (`kling template ls -json` element) |
| `machine squeeze` | `{"id", "reclaimed_mib", "guest_free_mib", "rss_mib"}` |
| `cp` | `{"machine", "path", "size"}` plus `mode` going in, `dest` coming out (`-json` needs a file, not `-`) |
| `doctor` | `{"ok", "checks": [{"name", "state", "detail", "fix"}]}`, one entry per check, `kling up -check`'s included |

**Keys.** An object that is a thing has `id` (the full id; tables show 12 characters)
and/or `name`; its condition is `state` (`running`, `frozen`, `ok`, `warn`, `fail`,
`removed`...), never `status` (`plugin ls` still prints `status` next to `state` for 1.x
scripts). Sizes carry their unit in the key (`mem_mib`, `size`, `disk_free_bytes`) and
times are RFC 3339.

**Errors.** Without `-json`, an error is `error: <what>` and, when there is a clear next
step, a second line `try: <command>`. With `-json`, it is one line on stderr:

```json
{"error":"cannot talk to the daemon at /run/kling.sock: ...","code":"error","try":"kling doctor"}
```

`error` is for people and may be reworded; `code` is stable: the daemon's error code when
it sent one (`not_found`, `name_taken`, `disk_full`, `insufficient_memory`, the list in
`pkg/api/errorcodes.go`), or one of the CLI's own: `usage`, `daemon_too_old`,
`stale_golden`, `agent_capability`, `interrupted`, `error`. `try` is left out when there
is no hint. The exit code is the same with or without `-json`.

**Flags.** Flags go before or after the arguments (`kling rm m1 -f`), except after `--`
or the command of `exec`, `shell` and `compose exec`. A flag that does not exist, a bad
value or a missing argument is a usage error: exit code `2`, `error:` and `try: kling
help <command>`, never the flag package's raw list. `-h` prints the command's help.
Common meanings: `-json` JSON output, `-q` only ids, `-a` include stopped ones, `-f`
don't ask (or follow, in `logs` and `audit`), `-H` the daemon endpoint (socket or
`ssh://user@host`; else `$KLING_HOST`, the active context, the local socket), `-e K=V`
environment, `-w DIR` working directory, `-force` skip a safety check.

**Marks and colour.** `✓`, `!` and `✗` become `ok`, `!!` and `xx` with `NO_COLOR` set,
and `kling top -watch` only clears the screen with escape sequences on a terminal
without `NO_COLOR`.

## Exit codes

`kling`'s exit codes are part of the 1.x contract
([`compatibilidad.md`](compatibilidad.md)): a script can tell failures apart without
parsing the message.

| Code | Meaning |
|---|---|
| `0` | Success |
| `1` | Any other error |
| `2` | Usage: unknown command or subcommand, bad flag, missing or extra arguments (also a command name removed in 1.0) |
| `3` | The daemon speaks an older API than this `kling`: upgrade the daemon |
| `4` | Stale golden snapshot: the template was made by another VMM or version; refreeze it |
| `5` | The guest agent in the image lacks a capability the command asked for |
| `130` | Interrupted by Ctrl-C or SIGTERM (128 + SIGINT, like a shell) |

`kling exec`, `kling shell` and `kling try` exit with the code of the command that ran
inside the microVM (a `1` from `grep` is not a kling failure); they only fall back to the
table above when kling itself fails before getting one. An extension command exits with
the extension's own code.

## Requirements

- A host with KVM and `cpu: host` (or equivalent) so the virtualization extensions get through
- If it runs nested, nested virtualization enabled on the parent host
- `firecracker` + `jailer`, `e2fsprogs`, `squashfs-tools`, `curl`, `jq`
- On **macOS**: Apple Silicon with macOS 14+, natively with the `vz` backend (`kling-vz`,
  no root, no Linux VM); or M3+ with macOS 15+ running Firecracker inside a Linux VM with
  nested virtualization — see [On a Mac](#on-a-mac-apple-silicon)

## Scripts

| | |
|---|---|
| `scripts/install.sh` | curl-pipe-sh installer: downloads the release binary and verifies SHA256 |
| `scripts/release.sh` | Creates the tag and pushes it; triggers the release workflow |
| `scripts/10-provision-lab.sh` | Creates the lab VM on Proxmox |
| `scripts/20-install-firecracker.sh` | Installs Firecracker and jailer from a pinned release, checking its sha256 (`FC_VERSION` + `FC_SHA256` for another) |
| `scripts/30-fetch-artifacts.sh` | Discovers and downloads kernel + rootfs from CI |
| `scripts/40-bench-boot.sh` | Measures cold boot, snapshot and restore |
| `scripts/50-prepare-image.sh` | Injects `overlay-init` and registers the base image |
| `scripts/70-build-minimal-image.sh` | Builds the `min` base image, or a runtime-family base (`node`, `python`) |
| `scripts/71-build-glibc-base.sh` | Builds the glibc base with `chrome-headless-shell` (35% less disk, 3.4× faster startup than Alpine Chromium) |
| `scripts/81-base-image.sh` | The `base` image builder: a layer with packages and the generic guest agent (`kling image build -builder base`); also the layer engine of the `llm` builder |
| `scripts/builders/llm` | The `llm` image builder behind `kling ai model add`: llama.cpp + a pinned GGUF on a Debian trixie base |
| `scripts/96-von-bench.sh` | Benchmarks a VON model: cold and thaw to first token, tokens/s, memory of N replicas, seeds |

## Documentation map

| Document | What it covers |
|---|---|
| [`docs/README.md`](README.md) | Index of everything under `docs/` |
| [`docs/extensions.md`](extensions.md) | Write an extension in 10 minutes: `examples/hello-extension`, the manifest field by field, `kling plugin install` |
| [`ext/mcp/README.md`](../ext/mcp/README.md) · [`ext/sandbox/README.md`](../ext/sandbox/README.md) | The MCP and sandbox extensions |
| [`docs/kubernetes.md`](kubernetes.md) | `kindling-operator`: sandboxes from Kubernetes (Spanish) |
| [`docs/api.md`](api.md) | The daemon HTTP API that extensions build on |
| [`docs/exec-sandbox.md`](exec-sandbox.md) | Sandboxes, streaming exec and file copy for code agents |
| [`docs/von.md`](von.md) | Small LLMs from golden snapshots: usage, design, benchmarks, GPU plan |
| [`SECURITY.md`](../SECURITY.md) | Threat model, barriers, and what is NOT solved |
| [`CHANGELOG.md`](../CHANGELOG.md) | Per-version changes; release notes for [v0.2.0](RELEASE-v0.2.0.md) and [v0.3.0](RELEASE-v0.3.0.md) |
| [`docs/mac-arm64.md`](mac-arm64.md) | Apple Silicon: the Lima recipe, limits, and cold-start levers |
| [`docs/three-layers.md`](three-layers.md) | Layered images: design, measurements, runtime families |
| [`docs/auditoria-estabilidad-2026-08.md`](auditoria-estabilidad-2026-08.md) | The stability & determinism audit: root causes, before/after numbers |
| [`docs/chispa.md`](chispa.md) · [`docs/CHISPA-EVAL.md`](CHISPA-EVAL.md) | Chispa, the tiny linear classifier: features, `.chispa` format, cascade; its evaluation on real commits |
| [`docs/chispa-serverless.md`](chispa-serverless.md) | Chispa as a serverless kindling task: one frozen golden snapshot per task, `kling ai chispa deploy`, measured thaw and throughput vs. in-process |
| [`docs/intent.md`](intent.md) | Intent tasks of the AI gateway: templates → Chispa intent + Chispa-slots → encoder, gated; domain as a JSON schema or a Go `intent.Domain` (Spanish) |
| [`docs/domotica.md`](domotica.md) · [`docs/DOMOTICA-EVAL.md`](DOMOTICA-EVAL.md) | The smart-home example's decisions (`kindling-domotica`, a separate program in `examples/domotica`): demo templates → Chispa intent + Chispa-slots, free datasets and their licenses, evaluation (Spanish) |
| [`docs/demo-domotica.md`](demo-domotica.md) · [`examples/domotica`](../examples/domotica/README.md) | The demo room: layer 4 (LLM with JSON output) and the web page that shows every layer's decision and microVM (Spanish) |
| [`docs/ai-gateway.md`](ai-gateway.md) | The AI gateway: Chispa classifies, VON generates, the cascade only with an eval that backs it, scale to zero, OpenAI API, measured numbers |
| [`docs/densidad-zram.md`](densidad-zram.md) | zram for density: when it helps, and how to measure it |
| [`docs/aislamiento-por-sesion.md`](aislamiento-por-sesion.md) | One microVM and one disk per MCP session: the options weighed, the design, measured cost (Spanish) |
| [`docs/db.md`](db.md) · [`docs/db-ask.md`](db-ask.md) | `kling db`: a disposable Postgres per microVM, roles, branches, `doctor`, `tenant-check`, `diff`, masked `clone`; questions in natural language, also from a web page (Spanish) |
| [`docs/mysql.md`](mysql.md) | MySQL and MariaDB: the credential proxy (`-type mysql`) and MariaDB copies in `kling db` (Spanish) |
| [`docs/db-engines.md`](db-engines.md) | Redis and SQLite copies in `kling db`, and why not MongoDB (Spanish) |
| [`docs/authz.md`](authz.md) | Per-operation authorization on the daemon socket: admin and tenant roles by peer credentials, what each role can do (Spanish) |
| [`docs/postgres.md`](postgres.md) | Connect your own Postgres through the credential proxy: Docker, LAN/VPC, Neon, Supabase, RDS (Spanish) |
| [`docs/grafos.md`](grafos.md) · [`docs/grafos-diseno.md`](grafos-diseno.md) | `kling graph`: several machines and the edges between them, frozen, snapshotted and forked as one (Spanish) |
| [`docs/cow.md`](cow.md) | `daemon.cow`: reflink disks for `run -from`, the three modes and measurements (Spanish) |
| [`docs/hallazgos.md`](hallazgos.md) | Field notes — things that take hours to figure out on your own |
| [`docs/releases.md`](releases.md) | One tag, one release: every asset, `SHA256SUMS`, how to cut a release |

## Roadmap

> Historical: the phases that took kindling from a lab experiment to v0.4. What
> changed after that is in [`CHANGELOG.md`](../CHANGELOG.md).

- [x] **Phase 1** — Lab: a microVM that boots, snapshot/restore measured
- [x] **Phase 1.5** — `kling`: lifecycle, states, events, local and SSH transport
- [x] **Phase 1.6** — Overlays, sparse snapshots and golden snapshots with shared memory
- [x] **Phase 2** — TAP networking with one namespace per microVM
- [x] **Phase 2.5** — Hardening: dropped privileges, filtered egress, rate limits
- [x] **Phase 2.6** — Minimal image, TTL, CPU cgroups, reconciliation and watchdog
- [x] **Phase 3** — A real MCP server inside, speaking native Streamable HTTP, no bridge
- [x] **Phase 4** — Gateway: route call → restore → proxy → reap on idle
- [x] **Phase 5** — stdio→HTTP bridge: servers that only speak over pipes, too
- [x] **v0.2.0** — Installable and authenticated: `kling up`, gateway token, volumes, catalog
- [x] **v0.3.0** — Dense and parallel: replicas, layered density, MMDS secrets, allowlist, Mac arm64
- [x] **v0.4.0** — Self-recovering: `heal`, real `verify`, health from traffic, hardening audit

### What is still unresolved

The roadmap is complete; the project is not. What remains, ordered by how much it hurts:

- **A shared writable filesystem across microVMs.** A volume has one writer by ext4's
  physics; state shared across services still goes through a linked memory service.
- **The missing barriers** are listed in [SECURITY.md](../SECURITY.md): jailer refuses to
  start a machine without it by default on Linux, but `KLING_JAILER=0` opts out; soft
  disk quotas, no encryption at rest.
- **`playwright` as a monolithic 2.5 GiB image** — the browser deserves its own base
  family ([`docs/three-layers.md`](three-layers.md)).

## Field notes

See [docs/hallazgos.md](hallazgos.md) — things that take hours to figure out on your
own, such as the fact that the artifact URLs in every tutorial on the internet return 404.
