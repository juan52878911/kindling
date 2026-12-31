# Changelog

Notable changes to kindling: the core, `kling-vz` and the extensions in `ext/`.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), one line per change.
Binaries for every release are on the [Releases](https://github.com/juan52878911/kindling/releases) page.

## [Unreleased]

### Added

- Off by default: `KLING_THAW_SPARE=1` on the daemon keeps an empty, jailed VMM ready for each frozen machine (Linux with the jailer; at most `KLING_THAW_SPARE_MAX`, 16). About 2 ms less per thaw for alpine and python, nothing clear for node; it costs about 2 MiB of RAM and 3.5 MiB of disk per frozen machine, and 2 ms more to remove one.
- Experimental, off by default: `KLING_FREEZE_LOG=1` on the daemon makes a small freeze durable with a single file write (37 to 22 ms for alpine), at the cost of a slower thaw when it comes right after.

### Changed

- Freezing a small copy again takes less than half the time (105 to 40 ms for alpine, 126 to 64 ms for node, x86 lab): small diffs are dumped to RAM inside the VMM's jail, and the daemon syncs data and seal in parallel.
- Memory the guest gave back is no longer stored in a frozen copy when its golden is empty there: a node copy frozen after half a minute idle takes 4.7 MiB on disk instead of 18.8, and freezes in 74 ms instead of 132.
- `freeze` and `rm` answer once the VMM's memory is back on the host, and the rest of its teardown finishes in the background (`rm` 26 to 5 ms); a machine with volumes still waits for its VMM to die.
- The store's overlay directory is mounted inside the VMM's own mount namespace (Linux 5.12+), so it no longer shows up in the host's mount table.
- `/run/kindling` lives in the guest's RAM, as a link to a root-only directory; `save` hashes while it syncs.
- Exec output written in small pieces is joined for up to 1 ms before it is sent: 8 MiB from `head` in alpine takes 164 ms instead of 900, and 2,000 lines 29 instead of 48. The first piece still goes out at once.
- A background process's small writes share one piece in its output buffer: 1 MiB written byte by byte takes 1.2 MiB of guest memory instead of 60.
- A thaw no longer holds its launch slot while a busy disk retires the dump's seal: it loads the memory paused and waits afterwards (12 at once: the batch's p95 goes from about 450-550 to 170-200 ms; the median is the same).
- A client that goes away once the guest of a thaw may run no longer cuts the load.
- Pausing or saving a machine the daemon is still trying to resume, after a failed freeze or a restart, answers with an error instead of going ahead.
- Freeze and thaw use 12-16 ms less CPU per cycle, and `kling` runs its short commands on one thread (exec 4.1 to 3.9 ms).
- Listing machines no longer waits, with the daemon's main lock held, for a cgroup write that ends a boot CPU boost.
- Runs and thaws no longer wait while another machine's memory is written to the copy-on-write store (12 node thaws at once: p50 about 15 ms less).
- Exec output, image import and the credential proxy cost less: a short exec allocates about 85% less in the daemon and the client, layers are decompressed, hashed and written at the same time, and the proxy keeps up to 16 connections open to a provider instead of 8.
- MCP and sandbox gateways do less work per request: proxied responses reuse their copy buffers, the sandbox ingress reads one sandbox instead of listing the host, counting a tenant's quota no longer lists every machine, and connections to linked MCP servers and sandbox ports are kept open under concurrency.

### Fixed

- MCP gateway: under sustained load the per-request liveness probe used up the host's ephemeral ports and a healthy instance was taken for dead; linked services no longer vanish when the daemon fails to list them; data race in the multi-host router when one conversation calls two services at once.
- kling-sandbox gateway: with auditing or OTLP on, request bodies over 256 KiB lost one byte.

## [1.0.0-rc.3] - 2026-12-30

### Upgrading

- Upgrade with `kling upgrade`.
- Run `kling image refresh` so existing images get the new guest agent: it is needed for the memory savings (executables preloaded into image snapshots, free page reporting in small blocks). Save templates again.
- Snapshot metadata is schema 6 and templates sign the image digest (`meta.json` schemas 4 and 5): older snapshots and templates still load, but ones written now don't load in older klings.
- New `daemon.idle_reclaim` (`auto` by default, `on`, `off`): idle machines drop their page cache and, on zram swap, swap out the rest. `off` disables it.
- After a machine is created, a spare jailed Firecracker waits for the next one (Linux). `KLING_SPARE_VMM=0` disables it.
- The credential store moves to version 4 once a credential uses `upstream`; an older kling refuses it.
- `ai.json` files that no longer load: a `chispa-decide` block with 0 or 2+ tenants when the registry has tenants (unless `shared`), and an `upstream` in a forbidden range.
- `kling db golden build -super-step` goldens built before need a rebuild; the `kling db ask` read-only role loses `pg_read_all_data` (existing roles too).
- Compose project and service names over 24 characters now end in a short hash; projects an older kling started are still found.
- macOS: sigv4 credentials and the per-machine `kling-credproxy` need a `kling-vz` or `kling-hv` from this release.
- Releases >= 1.0 need the `e2e-mac/kling-hv` commit status; the release-path Mac e2e is strict (psql, git and the Postgres golden required).

### Added

- Sandbox gateway: persistent tenants with a key API (`-state-dir`, `kling sbx tenant`/`key`, rotation with grace, instant revoke); per-tenant volumes; batch creation (`count`, `atomic`); background processes, sessions, a stateful Python/bash/JS `/code` interpreter; pause, resume, fork, metadata, metrics, `files/chmod`/`replace`, directory listing, ranges and tar upload.
- Sandbox gateway: HTTP and WebSocket ingress at `<port>-<id>.<domain>` with signed endpoint tokens, through the daemon's TCP tunnel (`GET /machines/{ref}/tcp`, capability `tcp-tunnel`); `-ingress-domain`.
- Sandbox gateway: minimal web console at `/console/`, optional OTLP export, a per-tenant audit log (`-audit-dir`, `GET /v1/audit`), and an OpenAPI 3.1 spec with a contract test.
- `kling sbx e2b` works with the real E2B SDKs (background commands survive the connection); `kling sbx osb` is an OpenSandbox 1.2.1-compatible API (41 of 90 operations, the rest answer 501); `kling sbx mcp` gives agents 16 sandbox tools.
- Python and TypeScript SDKs for the gateway, Apache-2.0, tested against the real gateway; Helm chart `kindling-sandbox` (operator and gateway); Kubernetes `Sandbox` CRD takes egress, vcpus, labels, env, volumes and paused, and a new `SandboxPool` CRD sizes a warm pool.
- Atomic sandbox claim: `POST /sandboxes/claim` (capability `sandbox-claim`) picks a pool machine and labels, names and renews it in one step.
- Background processes and sessions inside machines: `kling exec -d`, `kling proc`, `kling session`, `exec -s`; they survive freeze and thaw.
- Directories inside machines: `GET /machines/{ref}/files?list=1` and `format=tar`; `kling ls` and `kling cp` copy directories both ways.
- `kling egress set|show` and `PATCH /machines/{ref}/egress` change a running machine's egress mode and domains without a restart.
- AI gateway: `kind http` models (golden snapshot or fixed `upstream` with a circuit breaker), `kling ai model deploy` and `roll`, `spare` replicas, per-model `auth`, `limits` and `tenants`, `replica_auth`, `-drain`, `-proxy-timeout`, `-max-body`.
- Model loading: golden commit in one pass over the memory with per-phase `timings`; `POST /snapshots/{name}/warm` with `pin`; deadlines that grow with the model's size, `-stall`, resumable GGUF downloads, `keep_cache`.
- `kling machine credential -type sigv4` and `kling template credential -type sigv4` sign S3, R2 and GCS requests in the proxy; the guest only sees a placeholder key id. `-upstream` for HTTP credentials.
- `kling up -install` on Linux downloads the pinned firecracker and jailer (sha256 checked) and creates users and the unit; `install.sh` verifies the release signature with `kling` itself.
- Homebrew tap: `brew install juan52878911/kindling/kling` (final releases only).
- `kling image import -warm -disk 2G` sets the warm template's writable disk; recipes to run Claude Code, Codex and Playwright in a sandbox with the key kept in the credential proxy.
- Per-phase create metrics (`kling_create_phase_ms`), resync timings (`kling_resync_*`), `scripts/bench/` with an EC2 runner, and a kindling vs OpenSandbox comparison in `docs/benchmarks.md`.
- `kling sandbox fork -name`; `kling-mcp gateway -max-sessions`; volumes take labels; `KLING_COW_QUOTA=require`, `KLING_FORWARD_CHAIN=1`.

### Changed

- Freeze and thaw are faster on Linux: thawing a copy of a golden 63 → 26 ms, freeze punching zero pages in the daemon 146 → 78 ms, the VMM torn down while freeze finishes (`KLING_FREEZE_TRACE=1` logs the steps).
- Running machines take less host RAM on Linux with the same thaw and exec times: a 256 MiB node machine idle for 10 minutes 73 → 15 MiB, postgres 116 → 37, python 39 → 19; a new node machine from an image snapshot 63 → 14 MiB.
- Machines take less disk on Linux: a new overlay 8.4 → 0.4 MiB, a mounted 1 GiB volume 48.6 → 0.7 MiB, a frozen node machine's memory file 94 → 41 MiB (the guest drops its page cache before freeze; `KLING_SQUEEZE_BEFORE_DUMP=0` turns it off).
- `KLING_COMPRESS_FROZEN_AFTER=<duration>` (off by default) compresses the dump of a long-frozen machine: 2.1-2.3× less disk, about 15 ms more on a cold thaw.
- Freeze, save and fork dump only the changed memory; a frozen machine's VMM is killed after its dump is sealed, so a daemon killed during freeze no longer loses the memory.
- Network setup runs 11 processes instead of 23 (46 → 20 ms), keeps a pool of pre-mounted slots (`KLING_NET_POOL`, `KLING_NET_POOL_MAX`) and applies egress rules as one transaction; the daemon sleeps when no machine runs (73 → 5 wakeups/s).
- Cold boot: guests whose agent announces "net" get the network from the agent (`kling.net=`), about 24 ms less on hv.
- Create and thaw paths do less work: fewer fsyncs and hashes, parallel clones, the launch gate released after load, golden digests precomputed, a guest-agent probe once per VMM lifetime.
- kling-sandbox gateway: every error carries `code`, `DELETE /v1/tenants/{id}` returns 409 while the tenant owns resources (`?force=true`), `files/replace` is capped at 8 MiB, non-admin tenants see only their own metrics, a sandbox can't exceed its tenant's `mem_mib` or `vcpus`.
- AI gateway: `kling_ai_proxy_requests_total` `code` is a status class, `POST /v1/embeddings` is public, 502/503 carry no internal details, `von` and `embed` models default to `idle: remove` and are probed over HTTP, and a tenant token removed from `ai.json` stops working after a reload.
- Round 9 models: `-wait` grows with the model's size, Q8_0 catalog models default to more memory (Qwen2.5-1.5B Q8_0 2304 → 3136 MiB), the GGUF cache is deleted after baking unless `keep_cache`, and link-local and metadata destinations are refused for HTTP credentials.
- Templates record and sign the image digest and do not restore if it changed (`meta.json` schema 4); the machine's overlay size cap is set when its disk is created.
- `kling db branch -switch` gives up after `KLING_DB_SWITCH_TIMEOUT` (60 s); `db fork` of a branch copy drops its repo and branch labels; rotating or removing a Postgres or MySQL credential cuts the sessions open with it.
- `run -from` claims from the warm pool only when every other request field is zero; `POST /sandboxes/claim` needs a `kling.sandbox.claim` or `kling.owner` label.
- Linux: only root, the daemon and users of its socket can reach a machine's guest agent or its host-side link.
- Shared folders: much faster `ls -l`, `find` and module resolution, polling that skips unchanged directories; rw shares of one host folder share one quota; machines with shares get at least 256 MiB/s of network.
- A service's output in images built by kindling goes to `/var/log/service.log`; the last 30 lines reach the console when it dies.
- `kling-unpack` ships with releases; the daemon resolves a caller's role once per connection.

### Fixed

- Thaw: a machine frozen by v0.8-v0.20 kept no usable dump if its first thaw was refused or cut before loading, and neither did any machine whose seal was moved but failed to sync; both can be thawed again.
- Daemon: a `state.json` torn by a crash is recovered from the last settled copy; a cut commit, a cut thaw, a dead VMM and a restart in the middle of a thaw no longer leave stale dumps, orphaned VMMs or machines readopted with a stale clock.
- Restore: the guest resync waits up to 6 s for the network (120 of 120 concurrent creates succeed under load), a copy whose agent never answers is discarded and restored again, and clocks no longer go stale when the agent is slow.
- Guest agent: `/resync` and its second phase no longer cut or hang other calls, large session environments work, `GET /files` serves only regular files.
- MCP gateway and bridge: dead machines and shared servers are replaced, sessions and replicas are no longer leaked, bursts start the right number of replicas, requests from stdio servers reach the client, and `kling mcp health` and `heal` no longer mark healthy goldens unhealthy.
- Sandbox gateway: port ingress works against a real daemon, revoked endpoints and deleted tenants stop being served, pools refill without being lost, prewarmed sandboxes carry their snapshot version, quotas hold under concurrent creation.
- E2B shim: `commands.run` works in images without bash; the operator no longer leaves a second sandbox after a lost answer and re-reads its rotated token.
- Credential proxy: temporary STS keys are rejected clearly, objects with `Content-Encoding` arrive byte for byte, presigned URLs and chunked trailers are handled, and pgbouncer older than 1.25 works with a 3.2 client.
- kling-hv: snapshots with unreadable vCPU registers fail instead of saving a bad machine; the vsock thread no longer spins or stalls; a FLUSH with no writes no longer issues `F_FULLFSYNC` (1.2 s → 2.5 ms for 300); the CPU cap charges the whole process.
- macOS: the 121st machine gets a 507 naming the Hypervisor.framework cap; TCP buffers share a 256 MiB budget; thaw with credentials is 47-49 → 41 ms; an M4 under kling-vz no longer crashes OpenSSL on `sve2` without `sve`.
- Linux firewall: rules are restored after a reload and rechecked every 10 s, `egress set` back to `allowlist` after `none` works, and a guest can't fill conntrack (4096 connections per machine).
- `kling compose down -v` and `up` no longer touch another project's machines or volumes; `kling volume rm` refuses a volume a stopped machine still has.
- Shares: stale entries, FIFOs, atomic saves, watches over 1024 paths and quotas near the 64-bit maximum behave; stop and remove no longer hang on a dead NFS or SMB folder.
- CLI: an interrupted `kling exec` exits 130, `kling logs -f` follows without repeats, `kling cp` fails when closing the file fails, SIGHUP cleans up like Ctrl-C, and pre-release versions compare as semver.
- `kling db`: `sql` caps rows (`-max-rows`) and strips control characters, `rotate -resume` finishes a cut rotation, `clone` reports columns copied unchecked, and `db-golden*.sh` find the guest's IP on images with `kling.net=`.
- Built with Go 1.27.5 (GO-2026-6859, GO-2026-7052); the kindling-operator image builds again.

### Security

- Linux: new flows to a machine's agent from outside the host are dropped ahead of Docker, ufw and libvirt rules; a failed firewall install means no network instead of a warning; subnets are never shared after a failed netlink dump; the VMM cgroup caps swap.
- Credentials: `kling template rm` deletes a template's credentials; rotating or removing one rewrites the `.bak` copies; tenants can't set `upstream`, `host_ports`, `nested` or `publish`; macOS runs the credential proxy in its own sandboxed process (`kling-credproxy`).
- Template signature v3 also covers the agent flags (`meta.json` schema 5), and old templates are re-signed at start with their image digests.
- Daemon: connections are capped (4096, 1024 per tenant, the last 64 kept for admins), `/guest` bodies have a memory budget, `GET /events` is capped at 256 streams, guest responses are size-capped end to end.
- MCP gateway, `kling ai serve`, `kling phone` and the bridge refuse non-loopback Host and Origin without auth, MCP gateway can serve HTTPS (`-tls-cert`, `-tls-key`) and refuses plain HTTP off loopback without `-insecure-listen`.
- Sandbox gateway: tokens of at least 16 characters, tenant memory totals, revocation closes open connections, `Set-Cookie` loses its `Domain`.
- Image import and the ext4 reader reject hostile images (diff_id checks, extent trees, sparse files, 1024-layer limit); registry credentials go only to the registry's own host; the `.xz` decoder is bounded.
- `kling db`: the Postgres client refuses a server that skips the password, `clone` and `slice` stop on `ENABLE ALWAYS` triggers, `ask` with opencode gives the model no tools.
- `install.sh` requires a signed release as latest, runs only once fully downloaded, and talks https only; release builds run without the Go cache or persisted checkout credentials.
- Compose: variables are interpolated after parsing and environment values reach `image import` through a pipe, not a command line.

## [1.0.0-rc.2] - 2026-11-10

### Upgrading

- Upgrade with `kling upgrade`; from this release on it only installs signed releases.
- Run `kling image refresh` (or rebuild) so images get the new guest agent and its fixes.
- kling-hv templates with 2+ vCPUs saved by older builds may not restore; rebuild them.
- The daemon re-signs v1 templates at startup; unsigned ones must be recreated, and goldens written now don't load in older klings (`docs/actualizar.md`).
- Linux with the jailer: create the `kindling` user in the `kvm` group first, or machines won't start.

### Added

- Signed releases: minisign `SHA256SUMS.minisig` and SLSA provenance, checked by `upgrade`, `plugin install` and `install.sh`.
- Stable API v1: error bodies with a stable `code`, contract goldens, documented exit codes, `docs/compatibilidad.md`.
- `kling version` and `status -v` show API, VMM and guest agent versions; `kling image ls` flags old agents.
- Image snapshots: `kling run -image` restores a saved snapshot instead of booting cold (`-fresh` opts out).
- macOS: `kling run -host-port` lets a guest reach chosen ports on the Mac's loopback.
- kling-hv: opt-in virtio-fs shares (`:virtiofs`), `-nested` on M3+, `fstrim` support and up to 64 vCPUs.
- The daemon squeezes and freezes idle machines under host memory pressure (`daemon.memory_pressure`).
- `/metrics` gains per-machine and daemon resource series; admins get `/debug/pprof/`.
- `kling db up` without a template, `kling db sql`, `kling try -image <docker ref>` and `try -json`.
- `-json` on lifecycle commands; `kling compose` nested interpolation, port ranges and `exec -i`; macOS volume `sync=` modes.

### Changed

- Templates must be signed: unsigned ones no longer restore (`daemon.require_signed off` opts out).
- Signed releases are required from 1.0 (release candidates included): `upgrade` (also `-from-dir`), `plugin install` and `install.sh` refuse unsigned ones without `-insecure`.
- `kling sbx gateway` listens on `127.0.0.1:8090` by default; off loopback it needs TLS or `-insecure-listen`.
- kling-sandbox reserves `kling.*` labels and `/v1/hosts` needs an admin; `kling phone view` serves under a random path.
- Admission: Linux jailer without a `kindling` user refuses machines; macOS caps declared memory at 4× RAM (`KLING_MEM_OVERCOMMIT`).
- `allow_domains` rejects wildcards, IP addresses and non-punycode names (`a.com` already covers subdomains).
- Linux: per-machine caps of 1000 new connections/s and 300 packets/s per destination IP (needs `xt_hashlimit`).
- `kling db clone`: the source must be reachable from where it runs; dumps capped by `-max-dump` (8G) and one hour.
- New limits: rw shares 32 GiB / 1M entries (`daemon.share_max_*`), 64 labels or 4 KiB, 256 `allow_domains`.
- `kling plugin install x@vOLD` refuses a downgrade; `kling mcp import/add/link` refuse dotted service names.
- API: status codes normalised before the freeze; 404/405 and gateway errors are JSON with `code`; `POST /graphs` rejects unknown fields.
- CLI: usage errors exit 2, notes go to stderr, `doctor -json` has `checks[]` instead of `runtime_report`, `KLING_SOCKET` ranks after contexts.
- Guests: Debian images boot the Go init, the agent refuses callers inside the guest, new volumes have no `lost+found`.
- 1.x surface: Go API is `pkg/api`, `pkg/plugin`, `pkg/config` (the rest of `pkg/` is internal); on-disk formats are versioned.
- kling-hv is stable, and much faster on the Mac (thaw p90 2 s → 39 ms).

### Removed

- CLI aliases deprecated since v0.18 (`rmi`, `images`, `volumes`, `info`, kling-mcp `add`, `gateway`…); they exit 2 naming the new command.
- `kling run -cpu` (use `-cpu-pct`) and `-vcpus` in `kling ai chispa deploy` and `kling ai retrain` (use `-cpus`).
- `-token` on `kling mcp connect` and `migrate`: use `KLING_GATEWAY_TOKEN`, `-token-file` or `gateway.token`.

### Security

- Linux: a machine reaches only its own host-side services; host IPs, floods and conntrack exhaustion are blocked.
- Linux allowlist DNS hardened against spoofed answers; seeded IPs expire; shared-hosting domains get a warning.
- Linux jailer hardened: own PID namespace, verified API socket peer, read-only volumes really read-only.
- `e2fsck`, `resize2fs` and `debugfs` run confined, never with the daemon's privileges.
- macOS: tighter VMM sandbox profiles, port forwards bound to their machine, minimal VMM environment.
- Snapshot signature v2 also covers labels, limits and the memory dump.
- Live shares: swapped symlinks and kindling's own data root can no longer be shared; rw shares have quotas.
- A guest can no longer redirect daemon or gateway requests, send terminal escapes, or call its agent from inside.
- kling-hv: a guest can no longer stall freeze, commit or squeeze, or crash the VMM with malformed device input.
- Multi-tenant: kling-mcp sessions bound to their tenant; kling-sandbox claims race-free, metrics and host errors scoped.
- Internal: `kling db` clone/auth checks, root `kling upgrade` and extension discovery hardened; SECURITY.md documents known limits.

### Fixed

- Freeze, thaw and daemon restart no longer leave stale dumps, double VMMs or machines stuck `warm`/`failed`.
- A dead VMM is noticed at once and reported with its last console line.
- kling-hv: multi-vCPU restores, CPU hotplug, SVE on M4, KASLR and network/vsock stalls.
- Guest agent: the vsock listener survives `EINTR`; a busy agent answers 429 `guest_busy` (needs the new agent).
- `kling run -e` variables reach a debian image's `service` (rebuild the image).
- `exec` silent for over 5 minutes no longer times out; an interrupted `exec` says why.
- MCP gateway and scheduler: no leaked or prematurely frozen instances; sessions survive in-flight calls.
- kling-sandbox: one hung host no longer serialises claims; failed prewarmed sandboxes are replaced.
- OCI cache, builds, `state.json` and `kling upgrade` are crash- and disk-full-safe.
- Compose/graph YAML block scalars work; the credential proxy no longer passes truncated streams as complete.
- The release upgrade e2e handles prerelease tags and signed 1.x releases; v1.0.0-rc.1 was tagged but never published.
- Internal: docs commands checked by a test, wider macOS CI, `release.sh` fixes, fewer allocations and wakeups.

## [0.20.1] - 2026-10-28

The v0.20.0 tag never became a release: the new job that builds the guest kernel and the `min` image failed. This is the same code, so the release notes are those of 0.20.0.

### Fixed

- Release: `scripts/70-build-minimal-image.sh` and `packaging/homebrew/formula.sh` (and a few other scripts) were stored without the executable bit, so the release could not build the `min` image nor the Homebrew formula; CI now fails on any tracked `.sh` that is not executable (except sourced libraries).
- `kling upgrade` downloads from `KLING_UPGRADE_REPO` when set (a fork or a local mirror; https only, still checked against the release's `SHA256SUMS`).
- CI: `e2e-linux.yml` runs `90-e2e.sh`, `e2e-diff-freeze.sh` and `94-e2e-upgrade.sh` with real microVMs on KVM runners (nightly, on demand and on PRs that touch them), and a `lint` job runs govulncheck, staticcheck, shellcheck and `scripts/apidiff.sh` (the public Go API against the previous tag).
- `94-e2e-upgrade.sh` and `95-e2e-upgrade-mac.sh` upgrade from the previous published release (no longer pinned to v0.17), accept any state schema, and 94 downloads the new release over https from a local server instead of `-from-dir -insecure`; 95 covers kling-hv (`VMM=hv`).

### Changed

- `kling upgrade -rollback` refuses, before stopping anything, when the previous kling could not read what stays on disk (a format the new one wrote without a migration copy); `-force` rolls back anyway.
- `kling-hv -snapshot-formats` also prints its memory-file state version (`KLNGHV`), and a rollback on the Mac refuses to leave a frozen machine the previous kling-hv could not wake.
- Release tags with a hyphen (`v1.0.0-rc.1`) are published as prereleases, so `kling upgrade` and `install.sh` do not take them as the latest, and they do not move the operator image's `:latest`.
- `scripts/release.sh` tags the commit it checked, requires green CI on it and waits for that tag's own workflow run; release notes link the tag's `install.sh`, not main's.

## [0.20.0] - 2026-10-28

`compose up -d` with ports published by the daemon and idle projects that freeze on their own, live shares about 4x faster on the Mac, and fixes from a security and durability audit. Images and templates built before this release keep their old guest agent and today's share speed; rebuild them (`compose up -fresh`, `image import -replace`) to get the faster shares. Upgrade with `kling upgrade`.

### Added

- Releases ship the guest kernel and the `min` image for amd64 and arm64 (`vmlinux-<arch>.zst`, `min-<arch>.ext4.zst`), and `kling up` on a Mac downloads them when missing, checked against the release's `SHA256SUMS`: no Linux host needed for a first `kling run -image min`.
- Homebrew: each release attaches a `kling.rb` formula (darwin-arm64 and linux, depends on e2fsprogs, with a service that runs the daemon); `kling upgrade` refuses binaries in Homebrew's Cellar and points to `brew upgrade kling`.
- `/metrics`: `kling_machine_footprint_mib` (macOS), `kling_machine_cpu_seconds_total{core="p|e"}` (Apple Silicon; `all` on Linux), `kling_machine_energy_joules_total` (macOS), `kling_machine_state_seconds` and `kling_host_mem_available_mib`.
- `kling top` on macOS shows each machine's memory and %CPU (and the share on P-cores) instead of "no /proc".
- `kling doctor` warns about machines stuck mid-operation: a freeze that could not resume, or a removed machine whose VMM survived SIGKILL.
- `scripts/94-energia-mac.sh`: a reproducible energy bench on the Mac (no sudo), JSON in `docs/bench-data/`.
- The daemon publishes ports on 127.0.0.1 (`POST/DELETE /machines/{ref}/publish`, `GET /publish`, `RunRequest.Publish`, capability `publish`): they survive the CLI and a daemon restart, wake a frozen machine on the first connection, and go away with the machine. `kling run -p` and `kling compose up` use it; `kling ps` shows `PORTS`. UDP on Linux only.
- `kling compose up -d`, `compose ps`, `logs [-f] [service]`, `exec`, `stop`/`start` (freeze/thaw), `restart`, `down -v`; `-f`/`-p` before the subcommand and Docker's long flags (`--detach`, `--volumes`, `--follow`...).
- `daemon.idle_freeze` (default 10m on macOS, 0 = never): a project with published ports and no connections for that long is frozen; the next connection wakes it. `kling.idle=keep` opts out.
- Compose reads `.env` next to the file, `$VAR` without braces, and fails on `${VAR:?msg}` like Docker. `ports: "80"` takes a free host port.
- `docs/docker-a-kindling.md`: Docker and Compose commands and keys, one by one; compose warnings link to it.

### Changed

- The per-microVM network limit is no longer a fixed 16 MiB/s: `daemon.net_mibps` (or `KLING_NET_MIBPS`) sets the default and `RunRequest.net_mibps` asks for another; `kling run -share` and compose ask for 256. Reading a shared folder in the lab went from 21 to ~167 MiB/s (p50, n=5); writes stay at ~12 MiB/s (not the limiter).
- Live shares are faster: the agent acknowledges writes once it has the data and sends contiguous ones together (errors come back on the next write, `fsync` or `close`), reads ahead 4 MiB instead of 128 KiB, caches symlink targets, and the daemon allows 8 large operations in flight per session instead of 4. An older agent or daemon keeps the previous behaviour.

### Security

- Live shares: two relative symlinks that were each valid could add up to point outside the folder (`x -> a/up/../..` plus `a/up -> ..`). Targets must now be canonical (`..` only at the start), the link's directory may not be named through another link, and a concurrent `rename` can no longer race the check.
- Credential proxy: a 502 on a presigned SigV4 URL no longer echoes the outgoing URL (real access key id and signature); the real access key id and the signature the proxy emitted are redacted in S3 errors and `Authorization` echoes.

### Fixed

- `kling upgrade -from-dir` refuses a directory without `SHA256SUMS` unless you pass `-insecure`, and fsyncs the directory after swapping each binary.
- `internal/share` builds on 32-bit Linux (`linux/arm`, `386`): stat times are widened to int64.
- A dump or a golden is stamped with the VMM that launched the machine, not the daemon's: a `kling-vz` machine readopted by a daemon set to `hv` no longer looks restorable by `kling-hv`.
- Ctrl-C on `kling freeze` no longer kills the machine: the dump finishes, and a resume that fails is retried by the daemon instead of a SIGKILL.
- A thaw whose client left after the memory was loaded still resyncs the guest's clock and RNG.
- `kling rm` keeps the network and disk of a machine whose VMM survives SIGKILL until it exits.
- Leftover commit dumps (`.commit-mem.file`, the size of the RAM) are removed on daemon start and on stop.
- `POST /machines` answers 4xx to request errors (unknown image or snapshot, bad `on_ttl`, `disk_mib`, `mem_max_mib`) and lifecycle calls answer 500, not 400, to host errors.
- Battery mode resumes a machine when a request came in while it was being paused.
- A paused machine resumed after the Mac slept gets its clock resynced.
- On battery the daemon's watcher wakes less when no machine runs, on a fixed grid; dot-names in the root no longer count as `kling-vz` dumps for `daemon.vmm: auto`.
- A graph edge to a service that is not listening yet gets a reset at once (kling-vz/kling-hv) instead of an accepted connection that closes: on hv the test compose app answers in 0.25 s instead of 2.24 s (p50).
- Compose: an interrupted template prep no longer blocks the next `up` ("machine name is taken"); `up`/`down` refuse a project that belongs to another compose file, and two `up` of one project don't run at once.
- With `VolumeWait`, `NODE_PATH`/`PYTHONPATH` are computed after the volumes are mounted, for the service and for `exec`.
- Healthchecks run as the service's `user:`, not root (`ExecRequest.User`); `healthcheck: disable: true` wins over `test`.
- An exec, shell or file call that lands while the machine is being frozen (`daemon.idle_freeze`, or a freeze from another terminal) waits for the freeze and thaws it, instead of a 504 after 30 s or an EOF (hv, 15/15 raced execs answered; before, 1 in 3 failed).
- Compose: `PIN: 0123` keeps its leading zero; `0.0.0.0:` ports warn that they are published on 127.0.0.1 only.
- Live shares: recreating a file the host had just deleted (while the guest still had it cached) failed with `ENOENT`; the agent now answers `ESTALE` so the kernel looks it up again and creates it.
- Live shares: when the host's inotify queue overflows the daemon rescans every watched path and reports what changed, instead of dropping those changes; hitting the watch limit is logged once.
- kling-hv: pausing boosts the vCPU threads' QoS and re-kicks any vCPU that has not stopped after 1 ms (khv_pause p99 with 4 idle vCPUs on a loaded Mac: up to 104 ms before, 0.19 ms after).
- Durable writes on macOS: one F_FULLFSYNC per write instead of two (the temp file and the frozen state get an F_BARRIERFSYNC); Go's File.Sync already was F_FULLFSYNC.
- A freeze made by v0.8.0 or later with neither the in-progress mark nor the seal is no longer thawed as if it were a pre-seal freeze.
- kling-hv: a guest FLUSH on a persistent disk is now F_FULLFSYNC, like kling-vz's full sync mode (a plain fsync on macOS stays in the SSD cache).
- kling-hv: the disk thread works on its own copy of the queue, and queue size and addresses are ignored while the queue is ready (a hostile guest could write past guest RAM).

## [0.19.0] - 2026-10-28

macOS gets a second VMM, `kling-hv`, picked by the new default `daemon.vmm: auto`. A Mac that already has machines or goldens frozen with `kling-vz` stays on `kling-vz` until you switch with `daemon.vmm: hv`. Guest kernel changed: old goldens still restore, with a warning. Upgrade with `kling upgrade`.

### Added

- `kling-hv`: a macOS 15.2+ backend on Hypervisor.framework with its own VMM. Guest RAM is a mapped file, so copies share pages.
  - On an M4 (p50): thaw + exec 36 ms, `run -from` 40 ms, ~16 MiB per copy, 50 copies in 784 MiB. With `kling-vz` the same takes 176 ms and 218 ms and ~350 MiB per copy.
  - Devices: vsock, balloon, MTU 16K and EVENT_IDX.
  - CPU and energy: per-thread QoS, P/E-core CPU accounting and its own sandbox profile.
- `daemon.vmm: auto` (macOS default): the daemon picks hv when macOS is 15.2+ and `kling-hv` is signed and passes `--probe`; otherwise vz. `kling status -v` and `/info` say which and why.
- Releases ship `kling-hv-darwin-arm64`; `install.sh` and `kling upgrade` install it; `kling up -install` writes the launchd agent.
- `kling compose up [-f compose.yaml]`: a dev stack in the foreground.
  - Bind mounts become live shares, `ports:` are published on 127.0.0.1 and the services' output is joined.
  - Each service keeps a warm template, named volumes included: a repeated up of postgres with `pgdata` takes 0.36 s on hv.
  - Every service reaches every service on its networks; `service_healthy` runs the real healthcheck.
  - `command:`/`entrypoint:` apply per machine without re-importing; `platform:` and `logs -t` are supported.
- `kling run -p HOST:GUEST`, `run -platform`, and `RunRequest.Cmd`/`Entrypoint`/`VolumeWait`.
- amd64-only images on arm64 hosts: `image import -arch amd64` uses a pinned static qemu-user registered in binfmt_misc (opt-in, ~16x slower on CPU).
- Live shares see host edits at once (kqueue/inotify), accept relative symlinks inside the folder (`npm install` works), and move up to 1 MiB per operation.
- macOS energy:
  - battery mode (`daemon.battery_mode`): background QoS and pausing of idle machines;
  - pause before the Mac sleeps, and a clock resync after it wakes;
  - `kling-vz` idles at ~1 wakeup/s instead of ~65.
- Images and templates:
  - `image import -warm`, `-slim`, `-isolate`, `-init image`, `-ulimit`/`-sysctl`, and layered imports over an existing base;
  - `template pool -n N`;
  - `volume clone`.
- `kling db` engines: Valkey, MySQL 8.4/9, FerretDB (MongoDB), ClickHouse and Garage (S3); the credential proxy re-signs SigV4.
- Egress-blocked machines report what they tried to reach; `docs/linux-arm64.md`.

### Changed

- macOS:
  - the VMM sandbox profiles have no per-port rules (`sandbox_init` 53-69 → 9 ms in vz), and the host loopback is closed to the VMM;
  - the daemon publishes snapshots itself (no keeper process);
  - the vz CPU brake only runs with a ceiling.
- macOS networking:
  - MTU 16384 (×3 throughput) and a vsock agent channel;
  - bigger user-space TCP buffers.
- macOS CPU:
  - the CPU ceiling charges efficiency-core time at its performance-core worth (×12 → ×4-5 slowdown at 25 %);
  - boot runs uncapped.
- Shares may be mounted under `/etc/*` (except `/etc`, `/etc/kindling`, `/etc/kling`); imported images resolve bare graph names (`search graph`).
- Guest kernel: `BINFMT_MISC`, pinned 6.1.140 tarball, arm64 errata; guests boot with lower timer churn.
- A wrong-architecture image lists the platforms it has.
- `kling rm` answers once the VM is dead.
- Release binaries are built with Go 1.27.3; the minimum Go stays 1.24. The release workflow runs the full test suite and pins actions.
- `kling-vz` targets macOS 14.0 and `kling-hv` 15.2 (both were stamped with the SDK version, 26.0).

### Fixed

- Egress `none`/`allowlist` let conntrack-INVALID packets through the netns FORWARD and the graph/DNS/credential accepts.
- macOS:
  - `kling-vz` died with SIGSEGV after balloon use;
  - a restored copy whose vsock went silent hung every agent request; it now closes every connection and falls back to TCP, and a short caller deadline is no longer taken for a silent channel;
  - two concurrent `kling-hv` vsock dials could swap connections;
  - the first `exec` after a cold boot waited ~1.2 s for a lost SYN;
  - OpenSSL died with `Illegal instruction` on M4 guests.
- Live shares:
  - freezing no longer gives EIO to an in-flight write;
  - vsock-attached shares were refused;
  - absolute host symlink targets no longer reach the guest.
- `compose`/`from-compose`: `POSTGRES_USER: app` no longer becomes `app.graph`; `-fresh` really reimports; a failed earlier up no longer blocks the name.
- Durability:
  - freeze and save fsync before sealing;
  - a full CoW store no longer cuts freeze/thaw at 5 s;
  - concurrent volume creates and state writes no longer clash.
- Guest `/exec` no longer waits for background grandchildren.
- MCP gateway and `kling-bridge`: session and retry fixes (#187).
- `kling-sandbox`: tenant quota fixes.
- Daemon: status codes (400/404/409/413), `events` lines over 64 KiB, and 60 s timeouts on freeze, thaw and start.
- Image import:
  - long or NUL file names are rejected;
  - fragmented files no longer fail;
  - a corrupt ext4 superblock no longer panics.
- `kling rm|stop|freeze|thaw|pause a b c` keeps going after a failure.

## [0.18.0] - 2026-10-11

On-disk formats changed: upgrade with `kling upgrade`, which keeps a backup and rolls back on failure.

### Added

- Run Docker images: `kling image import` and `kling run -image`, without Docker or root (#167, #171)
- Private registries: `kling registry login` (#171)
- `kling upgrade`: update kindling in place, with automatic rollback (#138, #171)
- `kling start` boots a stopped machine again (#170)
- `kling run -e` gives a machine its environment at boot (#168)
- Template copies get their own random state and machine-id: `image import -on-restore` (#180, #184)
- Per-tenant quotas (#170)
- `kling db`: Postgres goldens with extensions, faster branches (#125, #143–#150)
- `kling phone`: Android phones in microVMs (#119, #120)
- `debian` image builder, also on macOS (#157)

### Changed

- Daemon state, templates and credential stores are versioned (#140, #141)
- macOS: older `kling-vz` can't restore new snapshots (#141)
- Frozen copies of a template thaw faster and use less disk (#167)
- Machines return unused memory to the host (#167, #170)
- Images build and unpack 2–3× faster (#172, #173)
- `kling stop` keeps the disk and drops the memory (#170)
- Short README; the full guide is `docs/guide.md` (#152)

### Fixed

- `kling run -ttl 0` means never; `run -from` warns about ignored flags (#182)
- Copies of a template reach the template's credentials (#182)
- `kling doctor` lists templates that can't be restored (#182)
- Freezes, saves and thaws check disk and memory first (#170)
- Docker images behave as they do in Docker (#170)
- Shared folders survive restarts and freezes (#142)
- Several race conditions in images, the gateway and networking (#170)

### Security

- Images are built by an unprivileged user (#168)
- Image downloads are verified and size-capped (#167, #171)
- The credential proxy never sends keys to another host (#133)
- macOS: each machine's `kling-vz` runs sandboxed (#131)
- No symlinks followed in jails or sockets; downloads pinned by sha256 (#129, #134, #139)
- Secrets stay out of the host process list (#155, #159)

## [0.17.0] - 2026-09-29

### Added

- `kling db`: disposable Postgres databases, one per microVM or git branch (#51)
- `kling db clone`, `diff`, `ask`, `rehearse`, `tenant-check`, `class` and `report` (#51, #99, #105, #109)
- MySQL, MariaDB, Redis and SQLite in `kling db` (#105, #109)
- `kling graph`: several microVMs with `link`, `depends`, `share` and `credential` edges (#51, #100, #109)
- Copy-on-write disk store: `run -from` no longer copies the whole golden disk (#51)
- Credential proxy for HTTP APIs and Postgres: keys never enter the guest (#47, #48, #49, #50)
- Per-session isolation for MCP services: one microVM per session (#52)
- Per-operation authorization on the daemon socket (#105)
- Android phones on kindling: K1 kernel, image-defined readiness, optional virtio-gpu (#101, #102, #103, #104, #106)
- Volume snapshots and rollback with `kling volume snapshot` (#49)

### Changed

- The daemon and `kling-vz` must be upgraded together (#100)
- The credential audit log moves out of the VMM's reach (#109)
- macOS: CPU cap uses short SIGSTOP pauses instead of pausing the VM (#108)
- Internal: CI triage example tweaks, e2e sections for `kling db` and graphs (#46, #100)

### Fixed

- The MCP gateway has a per-service replica cap (#48)
- `kling run -from` inherits the template's egress (#48)
- Two daemons on one host no longer wipe each other's network or subnet (#109)

### Security

- IPv6 is closed in every egress mode (#48)
- Per-credential method and path rules with `-allow-request` (#48)
- Per-session MMDS secrets removed; the session id was not a secret (#48)
- `kling image put` on Linux no longer writes outside the image (#105)
- Copy-on-write store: each jail sees only its own instance directory (#51)

## [0.16.0] - 2026-09-27

### Added

- macOS: `-cpu-pct` now applies with the `vz` backend (#45)

### Security

- A guest can no longer reach host services through the host's public IP (#45)
- `kling save` and `fork` refuse machines with injected secrets (#45)
- macOS: only your user reaches a sandbox's agent (#45)
- macOS: `kling-vz` runs inside a sandbox profile (#45)

## [0.15.0] - 2026-09-27

### Added

- `kling sandbox fork`: branch a running sandbox into N copies (#42)
- Minimal custom kernel and faster boot (#42)
- `LICENSE` (Apache-2.0) and `docs/benchmarks.md` (#42)

### Changed

- Jailer is mandatory by default on Linux (#42)
- `kling logs` returns at most 4 MiB (#42)
- `rm`/`stop`/`freeze` wait for a machine that is still starting (#42)

### Fixed

- Machine lifecycle, `kling save` locking and Firecracker dump/restore timeouts (#42)
- Bounded serial console, allowlist DNS resolver and shared-folder descriptors (#42)

### Security

- Path traversal through escaped URL names (#42)
- Frozen machines' memory is no longer world-readable (#42)
- A compromised VMM can no longer rewrite kernels, images or goldens (#42)

## [0.14.0] - 2026-09-26

### Added

- `kling` with no arguments shows where to start; one help system for every command (#41)
- Size and duration units: `-mem 512M`, `-ttl 10m` (#41)
- `-q` on every `ls`; `next:` hints after creating something (#41)
- Generic intent tasks in the AI gateway (#41)

### Changed

- New names: `save` (was `commit`), `template ls|inspect|rm`; old names stay as aliases (#41)
- Extensions get a namespace (manifest v2); MCP commands live under `kling mcp` (#41)
- `frozen` state shown in `ps`, `inspect`, `top` and the API (#41)
- The home automation demo is a separate program, `kindling-domotica` (#41)

## [0.13.0] - 2026-09-26

### Added

- `kling plugins install|ls|rm|enable|disable` (#40)
- `-json` on `sandbox ls`, `context ls`, `config show` and `version` (#40)
- Errors suggest the next step when it is known (#40)
- `scripts/install.sh --with mcp,sandbox` installs extensions (#40)

### Changed

- One repo: kling-mcp and kling-sandbox move to `ext/` and ship in the same release (#40)
- `ai`, `chispa` and `models` become built-in extensions (#40)

## [0.12.0] - 2026-09-25

### Added

- `kling ai serve`: AI gateway with Chispa and small LLMs, scaling to zero (#26)
- Chispa: tiny linear classifier, same bits on amd64 and arm64 (#22)
- `kling models`: small on-demand LLMs in microVMs (#25)
- Serverless Chispa: one task per frozen microVM (#31)
- `kling ai retrain`: Chispa learns from what slower layers resolved (#34)
- `kling pause`: paused level wakes in about 2 ms (#35)
- CI failure triage example (`examples/ci-triage`) (#36)
- Home automation demo (`examples/domotica`) (#27, #29, #33)

### Changed

- Waking a frozen machine drops from 152 to 27 ms (#35)

### Fixed

- The daemon no longer freezes a gateway instance mid-request (#23, #24)
- `max_replicas` is a hard limit; shrinking a layer no longer corrupts it (#37)

## [0.10.0] - 2026-09-23

### Added

- Shared folders: `kling run -share` with copy, read-only and live read-write modes (#21)

### Fixed

- The systemd daemon reads root's configuration (#21)

## [0.9.1] - 2026-09-23

### Fixed

- Guests resync clock and entropy after every restore (#20)
- Jailed machines are re-adopted after a daemon restart (#20)
- Scheduler `Bind` no longer overwrites a session pinned elsewhere (#20)

## [0.9.0] - 2026-09-23

### Added

- Native macOS backend (`kling-vz`), selected with `daemon.vmm vz`, no root (#18)
- `kling images copy` moves an image between daemons (#18)

## [0.8.0] - 2026-09-23

### Added

- Elastic memory with `kling run -mem-max` (#16)
- Admission by real memory pressure and load-based scaling (#16)

### Fixed

- Half-written freeze dumps and interrupted commits are detected and cleaned (#16)

### Security

- Snapshots are signed with a host key (#16)
- The guest proxy only reaches the agent port and declared ports (#16)
- Jailer is used by default when installed (#16)

## [0.7.0] - 2026-09-23

### Added

- `kling shell`: interactive terminal inside a microVM (#14)
- `kling sandbox create|ls|renew|rm` (#13)
- `kling exec` with streaming output and `kling cp` for files (#13)
- `-on-ttl freeze` keeps an expired sandbox frozen (#14)

### Fixed

- No leftover Firecracker processes after a failed start (#14)
- TTL no longer resets on wake (#14)

## [0.6.0] - 2026-09-23

### Added

- `base` image builder in the core (#12)
- Extensions can declare units started by `kling up` (#12)

### Changed

- MCP commands and `kling-bridge` move out of the core into kindling-mcp (#12)
- `kling images refresh` becomes `kling mcp refresh-bridge` (#12)

## [0.5.0] - 2026-09-23

### Added

- `kling` extensions: any `kling-<name>` on the `PATH` (#11)
- Named image builders, and `kling images cat|put` (#11)
- `kling-guest`, a generic guest agent (#11)

### Fixed

- `-bundle` copies `package.json` next to the bundle (#9)

## [0.4.0] - 2026-08-28

### Added

- `kling mcp heal` with a systemd timer (#5)
- `kling images rm` (#6)
- glibc base image with `chrome-headless-shell` (#5)

### Changed

- Waking drops from 4.3 s to about 0.2 s (#5)

### Fixed

- Permanent 502 from the gateway after a dead instance (#5)
- 32 silent failures: panics, locks, volumes, durable writes (#5, #6)

### Security

- The gateway no longer forwards its own token (#5)
- Images are no longer world-readable (#5)
- The bridge no longer listens on the network by default (#5)

## [0.3.0] - 2026-08-13

### Added

- Per-service replicas: the same tool in parallel (#2)
- `kling migrate` moves an MCP server to kindling, keeping its name (#2)
- Per-session secrets via MMDS (#2)
- Domain allowlist egress mode (#2)
- `kling squeeze` returns RAM to the host (#2)
- HTTP/SSE proxy mode in the bridge (#2)
- Apple Silicon support, limited (#2)

### Fixed

- `GET` without a session returns 405, not 404 (#2)

## 0.2.0 - 2026-08-11

### Added

- `kling up` and `kling status` replace manual install scripts
- The gateway requires a token
- `kling search` and `kling add` against the official MCP registry
- Persistent volumes and `kling volume populate`
- `connect -install` supports 7 AI clients

## [0.1.0] - 2026-08-08

### Added

- One-line install from releases, with SHA256 verification
- Multi-platform release binaries

### Fixed

- Stateful snapshots no longer break restores

[Unreleased]: https://github.com/juan52878911/kindling/compare/v1.0.0-rc.3...HEAD
[1.0.0-rc.3]: https://github.com/juan52878911/kindling/releases/tag/v1.0.0-rc.3
[1.0.0-rc.2]: https://github.com/juan52878911/kindling/releases/tag/v1.0.0-rc.2
[0.20.1]: https://github.com/juan52878911/kindling/releases/tag/v0.20.1
[0.20.0]: https://github.com/juan52878911/kindling/releases/tag/v0.20.0
[0.19.0]: https://github.com/juan52878911/kindling/releases/tag/v0.19.0
[0.18.0]: https://github.com/juan52878911/kindling/releases/tag/v0.18.0
[0.17.0]: https://github.com/juan52878911/kindling/releases/tag/v0.17.0
[0.16.0]: https://github.com/juan52878911/kindling/releases/tag/v0.16.0
[0.15.0]: https://github.com/juan52878911/kindling/releases/tag/v0.15.0
[0.14.0]: https://github.com/juan52878911/kindling/releases/tag/v0.14.0
[0.13.0]: https://github.com/juan52878911/kindling/releases/tag/v0.13.0
[0.12.0]: https://github.com/juan52878911/kindling/releases/tag/v0.12.0
[0.10.0]: https://github.com/juan52878911/kindling/releases/tag/v0.10.0
[0.9.1]: https://github.com/juan52878911/kindling/releases/tag/v0.9.1
[0.9.0]: https://github.com/juan52878911/kindling/releases/tag/v0.9.0
[0.8.0]: https://github.com/juan52878911/kindling/releases/tag/v0.8.0
[0.7.0]: https://github.com/juan52878911/kindling/releases/tag/v0.7.0
[0.6.0]: https://github.com/juan52878911/kindling/releases/tag/v0.6.0
[0.5.0]: https://github.com/juan52878911/kindling/releases/tag/v0.5.0
[0.4.0]: https://github.com/juan52878911/kindling/releases/tag/v0.4.0
[0.3.0]: https://github.com/juan52878911/kindling/releases/tag/v0.3.0
[0.1.0]: https://github.com/juan52878911/kindling/releases/tag/v0.1.0
