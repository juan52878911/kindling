# Changelog

Notable changes to kindling: the core, `kling-vz` and the extensions in `ext/`.
Format: [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), one line per change.
Binaries for every release are on the [Releases](https://github.com/juan52878911/kindling/releases) page.

## [Unreleased]

### Added

- Off by default: `KLING_THAW_SPARE=1` on the daemon keeps an empty, jailed VMM ready for each frozen machine (Linux with the jailer; at most `KLING_THAW_SPARE_MAX`, 16). About 2 ms less per thaw for alpine and python, nothing clear for node; it costs about 2 MiB of RAM and 3.5 MiB of disk per frozen machine, and 2 ms more to remove one.
- Experimental, off by default: `KLING_FREEZE_LOG=1` on the daemon makes a small freeze durable with a single file write (37 to 22 ms for alpine), at the cost of a slower thaw when it comes right after.
- Round 9 (load and models):
  - Commit of a golden in one pass over the memory, with a per-phase breakdown (`timings`) in the response; the model layer is read in one burst ahead of the guest.
  - `POST /snapshots/{name}/warm` prewarms a golden's memory into the page cache and, with `pin`, pins it in RAM (Linux); AI gateway blocks take `pin`.
  - Dump and load deadlines grow with the model's size, and `kling ai model add`/`deploy` show load progress; `-stall` gives up on a load that stopped moving.
  - The `llm` layer is built in Go on a glibc base made without debootstrap (`KLING_LLM_BASE=debootstrap` brings the old path back); GGUF downloads resume by ranges and the cache is sealed, and `keep_cache` (`-keep-cache`) keeps the GGUF after baking.
  - AI gateway: `spare` replicas restored and warmed ahead of traffic; per-replica `secrets` (MMDS or a credential through the proxy); `replica_auth`; per-tenant `alias`; `upstream` backends with a load probe, `health.grace` and `ca_file`.
  - `kling machine credential` and `kling template credential` take `-upstream` for HTTP credentials: the proxy dials that server instead of the domain.
- AI gateway: `kind http` models, any HTTP server as a golden snapshot (`port`, `contract`, `routes`, `health`) or a fixed `upstream` URL with a circuit breaker and a bounded queue; per-model `auth` (credential file added by the gateway), `limits` (`max_tokens`, `n`) and `tenants`; `/v1/m/{model}/…` for `chispa-decide` and `raw` backends; tenants reload with the registry; `-drain`, `-proxy-timeout` and `-max-body` on `kling ai serve`; `packaging/kling-ai.service`.
- `kling ai model deploy` makes a versioned golden snapshot of any HTTP server image and writes its `kind http` block; `kling ai model roll` serves another version and drains the old replicas.

- `kling up -install` on Linux downloads the pinned firecracker and jailer (sha256 checked), creates the kindling users, writes the unit and starts it (`-dry-run` shows the steps); `install.sh` installs into `/usr/local/bin` as root and prints the exact `sudo` command otherwise; a test ties the README's pinned version to a release.
- `kling sbx osb`: OpenSandbox 1.2.1-compatible API (lifecycle and execd) over the sandbox gateway, so the official OSB SDKs work by changing domain and key (the Python SDK passes 15/15 steps; 41 of 90 operations implemented, the rest a documented 501); the E2B shim now pauses, resumes and updates network instead of returning 501.
- Sandbox quickstart (`docs/quickstart-sandbox.md`, `scripts/quickstart-sandbox.sh`), five runnable examples in `examples/sandbox/`, a manual `sdks-release.yml` workflow (OIDC, nothing published until configured) and a complete `docs/README.md` index; the TypeScript SDK runs on Node >= 18 again.
- kling-sandbox gateway: `PATCH …/metadata`, `POST …/fork`, `GET …/metrics`, `POST …/files/chmod` and `POST …/files/replace`, in the OpenAPI spec and both SDKs; the open-quota warning also appears when a tenant is created or edited.
- kling-sandbox: the MCP server has 16 tools (adds run_code, pause, resume, list_files, open_port, set_egress, fork); the Kubernetes `Sandbox` CRD takes egress, vcpus, labels, env, volumes and paused and reports its endpoint; a new `SandboxPool` CRD sizes a template's warm pool through the admin-only `PUT /v1/templates/{name}/pool`.

- SDKs: the Python and TypeScript SDKs cover every operation of the gateway's OpenAPI spec except `shell`, are tested against the real gateway in a new `sdks.yml` workflow (Python 3.9/3.13, Node 22/24) and are Apache-2.0.

- kling-sandbox gateway: `/code` also runs bash and javascript, returns MIME `results` and `execution_count`, can be interrupted (`DELETE …/code/contexts/{cid}/execution`) and always ends in `done`; `GET /v1/sandboxes` filters by `state` and `label` and paginates (`limit`, `cursor`); `POST /v1/sandboxes` accepts `env`; endpoints can be listed and revoked; files support `Range`, `move`, `mkdir`, `search` and tar upload.

- kling-sandbox gateway: experimental Python interpreter, `POST /v1/sandboxes/{id}/code` and `/code/contexts` (stateful contexts as background processes in the sandbox, NDJSON events, 8 contexts per sandbox, 422 without `python3`).
- `KLING_COW_QUOTA=require` keeps instances out of the copy-on-write store (they get a full copy of their overlay) when no per-instance disk quota can be applied; `KLING_FORWARD_CHAIN=1` adds an opt-in `KINDLING-FWD` chain for hosts whose FORWARD policy is DROP (Docker).
- Resync: the guest agent reports its critical-path and origin-check times in the `/resync` reply; `KLING_RESYNC_TRACE=1` logs the split and `/metrics` exposes `kling_resync_guest_seconds` and `kling_resync_wake_seconds`.
- kling-sandbox gateway: `POST /v1/sandboxes/{id}/pause`, `POST /v1/sandboxes/{id}/resume` and `PATCH /v1/sandboxes/{id}/egress` (owner check as in the other sandbox routes, in the OpenAPI spec).
- `scripts/bench`: hygiene check between variants (no stray VMMs, netns or store mounts), c50 twice, pause measured at rest and during refill.
- Atomic sandbox claim: `POST /sandboxes/claim` (capability `sandbox-claim`) picks a running pool machine whose labels match, and labels it, names it and renews its TTL in one critical section; `404 no_claimable` when there is none.
- `scripts/bench/`: reproducible benchmark (`bench.py`, a per-phase table read from `/metrics`, and `ec2.sh`, which launches a nested c8i instance that terminates itself; `--dry-run` prints the plan).
- Every creation from a snapshot records its phase breakdown: `kling_create_duration_ms` and `kling_create_phase_ms{phase}` histograms in `/metrics`, and an additive `create` field on the machine (`api.CreatePhases`). `kling_operation_duration_ms{kind="restore"}` is unchanged (load only).
- `kling image import -warm -disk 2G`: sets the writable disk of the warm template and its copies (default 512 MiB). The Claude Code and Codex recipes use 2G: `npm install` did not fit in 512 MiB. Fails early against a daemon without the disk capability.
- kling-sandbox gateway: `GET /v1/sandboxes/{id}/files?list=1` lists a directory (same owner check as the other file routes, in the OpenAPI spec); the console and the Python/TypeScript SDKs (`files.list`) use it instead of `ls -la`.
- kling-sandbox gateway: `-console` flag (chart value `gateway.console`); the console is on by default with TLS or on loopback and off on plain HTTP outside loopback, and `/console/` answers 404 when off. The console `index.html` is now tracked (it was hidden by `.gitignore`).
- `api.Client.WrapTransport` (additive) wraps the HTTP transport; the gateway uses it with OTLP on so the `traceparent` reaches the daemons, and the daemon adds a well-formed `traceparent` to its request error log lines.

- kling-sandbox gateway: the `<port>-<id>.<domain>` ingress goes through the daemon's TCP tunnel (`api.DialTCP`, capability `tcp-tunnel`) when the host announces it, so binary bodies and WebSocket also work against `ssh://` hosts; `/guest` and `Publish` stay as the fallback for older daemons.
- kling-sandbox gateway: minimal web console at `/console/` (embedded HTML/JS/CSS, no CDN, strict CSP): list, create, delete, renew, exec stream, processes and logs, files, endpoints. The token stays in `sessionStorage`. See `docs/consola.md`.
- kling-sandbox gateway: optional OpenTelemetry export and a per-tenant audit log, with no new dependencies. `-otlp-endpoint` (or `OTEL_EXPORTER_OTLP_ENDPOINT`) sends one server span per request (method, route template, status, tenant name, sandbox, duration; never the token) and the `/v1/metrics` series every `-otlp-metrics-interval` as OTLP/HTTP JSON, continues an incoming W3C `traceparent`, and drops (and counts) spans instead of blocking when the collector is down. `-audit-dir` writes one JSON line per effectful action (sandbox create/delete/renew, exec with truncated argv and env names only, file write/delete with path and size, processes and signals, sessions, endpoints, tenant and key changes) to a 0600 size-rotated `audit.jsonl`, readable at `GET /v1/audit?since=…` (admins see all, tenants their own). Both are off by default and cost nothing when off. Helm values `gateway.otlp` and `gateway.audit`; see `docs/observabilidad.md`.
- kling-sandbox gateway: persistent tenants with a key API. `kling sbx gateway -state-dir D` keeps tenants (name, limits, admin) and keys in `D/tenants.json` (0600, atomic writes; keys stored only as salted hashes); admin-only `GET/POST /v1/tenants`, `GET/PATCH/DELETE /v1/tenants/{id}`, `POST /v1/tenants/{id}/keys` (the key is returned once), `POST …/keys/{kid}/rotate` (old key valid for a grace period) and `DELETE …/keys/{kid}` (instant revoke). `KLING_SANDBOX_TENANTS` keeps working and shows up as read-only. CLI `kling sbx tenant` / `kling sbx key`, `Admin` in the Python and TypeScript SDKs, spec and docs.
- Daemon: `GET /machines/{ref}/tcp?port=N` (`Upgrade: kling-tcp/1`, capability `tcp-tunnel`) tunnels raw bytes to a published guest port (`kling.ports`), waking a frozen machine; 256 tunnels per machine, 10 min idle timeout. `pkg/api`: `(*Client).DialTCP(ctx, ref, port)` returns the connection over the unix or SSH transport, so WebSocket and binary reach remote hosts.
- Helm chart `deploy/helm/kindling-sandbox`: the Kubernetes operator (CRD, minimal RBAC, single replica) and, optionally, the sandbox gateway (external hosts, tenants/TLS from existing Secrets, optional Ingress and `-ingress-domain`); `scripts/helm-check.sh` lints and templates it with each `ci/` values file and checks `crds/` against `ext/sandbox/deploy/`.
- kling-sandbox gateway: background processes and sessions in the `/v1` API. `POST/GET /v1/sandboxes/{id}/processes`, `GET|DELETE …/processes/{pid}`, `POST …/processes/{pid}/signal`, `GET …/processes/{pid}/output?offset=&follow=1` (NDJSON) and `POST/GET/DELETE …/sessions[/{id}]`, with `session` on exec; same owner check as exec and files (another tenant's sandbox is a 404), per-tenant caps (running processes and sessions per sandbox, concurrent `follow` reads; fields 8 to 10 of `KLING_SANDBOX_TENANTS`; 429) and the spec in `openapi.yaml`.
- `sdks/python` and `sdks/typescript`: `sandbox.processes.start/list/get/output(follow)/signal/kill/delete` and `sandbox.sessions.create/list/get/exec/delete`, `session=` on exec.
- `kling sbx e2b`: `commands.run(background=True)` now starts a background process of the sandbox, so it survives the client closing the connection; `Process/Connect` reattaches by pid or tag, and `Process/List` and `SendSignal` act on the sandbox's processes. Against a gateway without background processes the shim falls back to the connection-bound exec.
- `kling sbx mcp`: `sandbox_exec_background` and `sandbox_process_output` (output from an offset, state, `next_offset`).
- `PATCH /machines/{ref}/egress` and `kling egress set|show`: change a running machine's egress mode and allowed domains without a restart (one atomic `iptables-restore` swap, persisted, audited as a `machine.egress_changed` event). Narrowing it also closes the connections already open when the host has `conntrack`; otherwise only new connections are affected and the response says so. Capability `egress-set`; see `docs/egress-sni.md`.
- Directories inside machines: `GET /machines/{ref}/files?list=1` lists a directory (name, type, size, mode, mtime; truncated at 10 000 entries), and `format=tar` on `GET`/`PUT …/files` streams a directory as a tar or extracts one, rejecting `..`, absolute paths, escaping symlinks, devices and size or entry bombs. `kling ls <machine>:<dir>` and `kling cp` now copies directories both ways. Capability `files-dirs`.
- `docs/recetas/` and `scripts/recetas/`: recipes to run Claude Code (`claude -p`), Codex CLI (`codex exec`) and Playwright inside a sandbox, with the API key kept in the credential proxy instead of the VM; each script has `--dry-run` and a test checks no command carries the key.
- kling-sandbox gateway: batch creation, `POST /v1/sandboxes` with `count` (capped per tenant and globally, 16 by default) spreads the sandboxes across hosts with bounded parallelism and counts the whole batch against the tenant's quotas before creating anything; `atomic: true` makes it all-or-nothing (the ones already created are removed if one fails), otherwise a partial batch answers 207 with the failures. SDKs: `Sandbox.create_many` (Python) and `Sandbox.createMany` (TypeScript).
- kling-sandbox gateway: per-tenant volumes. `GET/POST/DELETE /v1/volumes` and `volumes: [{name, mount, read_only, clone_from}]` on sandbox creation; a tenant can't see or mount another's volume (404), and a sandbox is placed on the host that holds its existing volumes (409 when they are on different hosts). SDKs: `volumes` on create and `create/get/list/delete_volume`.
- Background processes and sessions inside machines with exec: `kling exec -d` starts a command that outlives the connection and prints its pid; `kling proc ls|status|out|wait|signal|rm` lists, reads (from an offset, or following), waits for, signals and forgets them; `POST/GET /machines/{ref}/processes[/{pid}[/output|/signal]]` and `DELETE .../{pid}`, with `Client.StartProcess`, `Processes`, `Process`, `ProcessOutput`, `SignalProcess` and `RemoveProcess`. The table (32 running, 64 kept) and each ring of output (1 MiB by default, 16 MiB at most) live in the guest agent, so a frozen and thawed machine keeps them; a restart or a copy of a snapshot does not. Capability `processes`.
- Sessions: `kling session create|ls|show|rm` and `kling exec -s ID` keep a working directory and environment across execs (`cd` and `export` stick, `unset` too), with an idle expiry (1 h by default, renewed by each exec); `POST/GET/DELETE /machines/{ref}/sessions[/{id}]`, `ExecRequest.Session`, `Client.CreateSession`, `Sessions`, `GetSession` and `RemoveSession`. Capability `sessions`. Both are additive: nothing in `pkg/api` was renamed or removed.
- `kling sbx e2b`: works with the real E2B SDKs. Sandbox ids are exposed as reversible, stateless base32 (safe in paths and DNS labels) instead of the gateway's `host/ref`; envd is identified by the `E2b-Sandbox-Id` header alone (`E2B_SANDBOX_URL`), still requiring `X-Access-Token`; new `-debug-sandbox <gateway id>` supports `E2B_DEBUG=true` on a loopback `-envd-listen`.
- `sdks/typescript`: dependency-free JavaScript SDK (ESM + hand-written `.d.ts`, Node >= 18, `@kindling/sandbox`) for the sandbox gateway `/v1` API: create, get, list, delete, renew, exec (NDJSON stream and wait), files read/write/delete/stat, typed errors; tests against a fake server.
- `sdks/python`: stdlib-only Python SDK (`kindling_sandbox`, sync and asyncio) for the sandbox gateway `/v1` API: create/get/list/renew/delete, exec (NDJSON stream and wait), files read/write/stat/delete, typed errors, tested against a fake server that follows the spec.
- kling-sandbox: OpenAPI 3.1 spec of the `/v1` gateway API (`ext/sandbox/api/openapi.yaml`, see `docs/sandbox-api.md`), with a contract test that fails when a route or a schema field drifts from the code.
- `kling sbx mcp`: an MCP server (stdio) that lets an agent create, list, exec in, read/write files of, renew and delete sandboxes through the gateway's `/v1` API; the token comes from `KLING_SANDBOX_TOKEN` and never appears in output.
- `kling sbx gateway -ingress-domain`: HTTP and WebSocket ingress to sandbox ports at `<port>-<id>.<domain>`. `POST /v1/sandboxes/{id}/endpoints` issues a stateless signed endpoint token (port, expiry, optionally public); the tenant's own Bearer also works, a frozen sandbox is thawed on first access, and the gateway's Authorization and cookie never reach the guest. Local hosts stream through the daemon's published port (full HTTP + WebSocket); `ssh://` hosts fall back to the buffered `/guest` proxy (text-only HTTP, WebSocket answers 501). Needs wildcard DNS and TLS; see `docs/sandbox-api.md`.
- `kling sbx e2b`: an E2B-compatible shim over the sandbox gateway. It serves E2B's control plane (`POST/GET/DELETE /sandboxes`, `timeout`, `refreshes`, `connect`) and, on the same listener, each sandbox's envd (Connect RPC in JSON: `process.Process/Start` streaming, `List`, `SendSignal`; `filesystem.Filesystem/Stat`, `ListDir`, `MakeDir`, `Remove`, `Move`; `GET/POST /files`). The E2B API key maps to the tenant token, never appears in logs or errors, and unsupported operations answer a clear 501. See `docs/e2b.md`.
- Volumes take labels (`labels` in `POST /volumes` and in `GET /volumes`); compose labels its volumes with the project and the compose file.
- macOS: `kling doctor` warns when the kernel or `min.ext4` that `kling up` downloaded come from another release, since `kling up` never replaces them.
- `kling-mcp gateway -max-sessions` caps the MCP sessions a tenant has open at once (default 256; without named tokens every client shares the `default` tenant).
- `kling sandbox fork -name` (and `name` in `POST /sandboxes/{ref}/fork`) names the copy; only with `-n 1`, and a taken name fails before the original is paused.
- Homebrew tap: `brew install juan52878911/kindling/kling`. Each final release updates it (release candidates don't); the release workflow needs a `HOMEBREW_TAP_TOKEN` secret for that.
- `kling machine credential -type sigv4` and `kling template credential -type sigv4`: hand an S3 (or R2, GCS) key to the credential proxy, which signs the guest's requests again with it; the guest only sees a placeholder access key id. Also on macOS, with a kling-vz or kling-hv from this release.

### Changed

- Freezing a small copy again takes less than half the time (105 to 40 ms for alpine, 126 to 64 ms for node, x86 lab): small diffs are dumped to RAM inside the VMM's jail, and the daemon syncs data and seal in parallel.
- Memory the guest gave back is no longer stored in a frozen copy when its golden is empty there: a node copy frozen after half a minute idle takes 4.7 MiB on disk instead of 18.8, and freezes in 74 ms instead of 132.
- `freeze` and `rm` answer once the VMM's memory is back on the host, and the rest of its teardown finishes in the background (`rm` 26 to 5 ms); a machine with volumes still waits for its VMM to die.
- The store's overlay directory is mounted inside the VMM's own mount namespace (Linux 5.12+), so it no longer shows up in the host's mount table.
- `/run/kindling` lives in the guest's RAM, as a link to a root-only directory; `save` hashes while it syncs.
- Exec output written in small pieces is joined for up to 1 ms before it is sent: 8 MiB from `head` in alpine takes 164 ms instead of 900, and 2,000 lines 29 instead of 48. The first piece still goes out at once.
- A background process's small writes share one piece in its output buffer: 1 MiB written byte by byte takes 1.2 MiB of guest memory instead of 60.
- A thaw no longer holds its launch slot while a busy disk retires the dump's seal: it loads the memory paused and waits afterwards (12 at once: the batch's p95 goes from about 450-550 to 170-200 ms; the median is the same).
- If the daemon and the VMM die during a thaw before the guest runs, the machine stays frozen with its memory instead of being stopped (Linux). A client that goes away once the guest may run no longer cuts the load.
- Freeze and thaw use 12-16 ms less CPU per cycle, and `kling` runs its short commands on one thread (exec 4.1 to 3.9 ms).
- Listing machines no longer waits, with the daemon's main lock held, for a cgroup write that ends a boot CPU boost.
- Runs and thaws no longer wait while another machine's memory is written to the copy-on-write store (12 node thaws at once: p50 about 15 ms less).
- Freeze and thaw are faster on Linux (docs/optimizacion-extrema.md):
  - Thawing a copy of a golden is about 2.4× faster (63 → 26 ms on the lab). With the CoW store, freeze now prebuilds the memory the next thaw loads (#349).
  - Freeze punches the zero pages of a dump in the daemon instead of running `fallocate --dig-holes` (146 → 78 ms), and refuses a dump that is a symlink or has a second hard link (#350).
  - The VMM is torn down while freeze punches, warms and prebuilds, and is still waited for before the dump is sealed (#351).
  - `KLING_FREEZE_TRACE=1` logs how long each freeze step takes.
- Machines take less space on Linux (docs/optimizacion-extrema.md):
  - Overlays, volumes and shares are formatted with their inode tables already zeroed, so the guest no longer writes them after mounting: a new machine's overlay 8.4 → 0.4 MiB, a mounted 1 GiB volume 48.6 → 0.7 MiB (#355).
  - Freeze asks the guest agent to drop its page cache before the balloon squeeze: a frozen node machine's memory file 94 → 41 MiB. The first new process after thaw reads its files from disk again; `KLING_SQUEEZE_BEFORE_DUMP=0` turns it off (#356).
  - `KLING_COMPRESS_FROZEN_AFTER=<duration>` (off by default) compresses the memory dump of a machine frozen for longer than that, with a checksum per block: 2.1-2.3× less disk, 30-55 ms more on its next thaw. Goldens and their copies are left alone (#357).
- Running machines take less host RAM on Linux, with the same thaw and exec times (docs/optimizacion-extrema.md). Memory of its own for a 256 MiB machine, 10 minutes idle: node 73 → 15 MiB, postgres 116 → 37, python 39 → 19.
  - Guests report free memory in small blocks (8 KiB up to 256 MiB of RAM, larger above) instead of 4 MiB, so most of what a guest frees goes back to the host. `KLING_FREE_PAGE_REPORTING=0` still turns reporting off.
  - `daemon.idle_reclaim` (`auto` by default, `on`, `off`; `KLING_IDLE_RECLAIM`, `KLING_IDLE_RECLAIM_AFTER`): a machine idle for 2 minutes drops its guest page cache. If the host swap is zram, the rest of its memory goes there; `on` uses any swap. On macOS only `on` does anything, and only with kling-hv. New metrics: `kling_idle_cache_drops_total`, `kling_idle_cache_dropped_mib_total`, `kling_idle_reclaims_total`, `kling_idle_reclaimed_mib_total`.
  - Image snapshots (`run -image`) include the service's executables and libraries where their memory is kept in a single compressed copy (Linux, jailer, Btrfs store), so machines share them: a new node machine 63 → 14 MiB.
  - Freeze and save wait up to 300 ms for the balloon to deflate, so each copy dirties about 1 MiB less.
  - Run `kling image refresh` so existing images get the guest agent this needs, and save templates again.
- Machine operations on Linux do less work (docs/optimizacion-extrema.md has every figure, better or worse):
  - Freeze, save and fork dump only the memory that changed and build the rest from the previous dump. A saved copy hashes only the 64 KiB leaves that changed (snapshot meta schema 6: older snapshots still load, and an older kling refuses these).
  - After a machine is created, one jailed, empty Firecracker waits for the next one and leaves after 2 minutes. `KLING_SPARE_VMM=0` turns it off.
  - A machine's network, Btrfs subvolumes and jail are set up without helper processes.
  - The memory of an image snapshot is kept once, compressed, in the Btrfs store, except for most of the pages a guest reads on wake-up: 62 → 63 MiB for node, 27 for python, 25 for alpine.
  - The store's loop device uses direct I/O, so the host doesn't cache its contents twice.
  - A compressed dump (`KLING_COMPRESS_FROZEN_AFTER`) is decompressed while the VMM starts: about 15 ms over a raw one on a cold thaw instead of 30-55.
  - The first new process after a thaw gets its files read ahead. On `-fresh` node machines it is still slower than before #356 (63 → 93-101 ms), in exchange for 81 → 29 MiB per frozen machine.
  - The daemon sleeps when no machine runs: 73 → 5 wakeups per second.
  - A frozen machine's VMM is killed after its dump is sealed, not before: killing the daemon during a freeze no longer loses the machine's memory, and a dump that can't be sealed leaves the machine running instead of failed. After a freeze or a commit cut by a daemon restart, the next freeze dumps all the memory.
  - A copy-on-write store that can't be mounted is no longer removed while a frozen machine's dump, or the image snapshot it builds on, lives in it.
- Fixed: the `db-golden*.sh` scripts (`kling db golden build`) could not find the guest's IP on images whose agent configures the network (`kling.net=`).
- Round 9 behaviour changes:
  - `-wait` on model builds and deploys defaults to a deadline that grows with the model's size instead of a fixed one.
  - The credential store moves to version 4 once a credential uses `upstream`; an older kling refuses it instead of misreading it.
  - Link-local and cloud metadata destinations are refused for HTTP credentials too, not only for database ones.
  - `ai.json` files that no longer load: a `chispa-decide` block with 0 or 2+ tenants when the registry has tenants (unless `shared`), and an `upstream` in a forbidden range.
  - On macOS, `replica_auth: network` replicas log a warning (any local process can reach their forward).
  - The builder's GGUF cache is deleted after baking unless `keep_cache` is set.
  - `kling ai model add -replace -rebuild` deletes the model's golden before rebuilding.
  - Q8_0 catalog models default to more memory (Qwen2.5-1.5B Q8_0: 2304 to 3136 MiB, plus the prompt cache): llama-server needs about half the weights again while loading them on x86. 4-bit models keep their defaults.
  - A service's output in images built by kindling goes only to `/var/log/service.log`; when the service dies, the last 30 lines go to the guest console (prefixed `service.log| `) before the `service exited with …` line.
- AI gateway behaviour changes:
  - `kling_ai_proxy_requests_total`'s `code` label is now a status class (`2xx`, `3xx`, `4xx`, `5xx`).
  - `POST /v1/embeddings` is now a public route: the OpenAI API to `embed` and `openai-embeddings` models.
  - 502 and 503 answers no longer carry internal error details; those go to the gateway's log.
  - `von` and `embed` models default to `idle: remove`: idle replicas, and those left at shutdown, are removed instead of frozen. `"idle": "freeze"` restores the old behaviour.
  - `von` and `embed` replicas are probed over HTTP on `/health` after a restore instead of a TCP dial.
  - A tenant token removed from `ai.json` stops working after a reload.
- Chispa golden snapshots (`kling ai chispa deploy`) record `cpu_pct` = 100 per vCPU instead of inheriting the daemon's 50 %.
- kling-hv: `F_FULLFSYNC` is capped per disk at 32/s (bursts of 32); above that a FLUSH settles with `F_BARRIERFSYNC` and the missing full sync follows, so a power cut can lose ~31 ms of FLUSHes but never their order (`docs/backend-hv.md`).
- Releases ship `kling-unpack` (Linux static, darwin arm64) and `install.sh` puts it in the daemon's `lib/` (`docs/imagenes.md`).
- Daemon: the system caller's role is resolved once per connection, so a group change applies from the caller's next connection (`docs/authz.md`).
- Pause and resume keep the "agent seen" cache (new `vmm_started_at`), so the first exec after a resume no longer probes the agent; on macOS `kling inspect` shows the VMM's own restore phases in `wake.vmm` and `create.vmm`, read after the reply.
- MCP gateway: the multi-host router queries hosts in parallel and remembers their services for 5 s; kling-bridge replaces the warm child after a session spends it; aggregator requests list snapshots once and catalog refreshes are single-flight.
- kling-sandbox gateway: a sandbox is resolved by id instead of listing the host, and key last-use is dumped outside the store lock.
- Python SDK reuses one connection per thread and one TLS context per client; the Go client keeps connections alive for long calls over the unix socket; the guest exec stream has an absolute deadline and `Client.Exec` enforces the output cap.
- Machines: pool refills yield the launch gate to waiting requests, the restore gate is taken after the VMM is spawned, an image-snapshot copy resyncs and starts over one guest connection, and the state.json snapshot is taken by the writer; kling-hv keeps only offered virtio features on negotiation and restore.
- The network slot pool grows with burst demand up to `KLING_NET_POOL_MAX` (default 64), refills 4 at a time when idle and shrinks 2 slots per 15 s when quiet.
- Cold boot: guests whose agent announces "net" get eth0 and lo configured by the agent over netlink (`kling.net=`) instead of the kernel's `ip=` (about 24 ms less on hv); older agents keep `ip=`.

- Create path: the fast state write before spawning the VMM no longer fsyncs, the host firewall check runs in parallel and is awaited before the guest resumes, `waitSocket` honours cancellation, memory reservation no longer stats every live machine, abandoned creations give their network slot back, and creations go ahead of slot replenishers.
- Shared folders: `ls -l`, `find` and module resolution no longer cost one host round trip per entry (READDIRPLUS, negative entries, long kernel caches with host watching); copy mode keeps file dates.

- kling-sandbox gateway: every error response carries `code`, 404/405 are JSON, and `POST …/exec` rejects unknown body fields.
- First use: `install.sh` verifies the release signature with the downloaded `kling` (no `minisign` needed) and installs `kling-guest` on macOS; `kling try` starts the daemon and picks or downloads an image; `kling up` fails when the daemon does not start, writes the overlay template without e2fsprogs, downloads the kernel and `min` on Linux, and gains `-uninstall`; the launchd agent throttles restarts and rotates its log.

- Network slots come with the `none` egress rules installed, so a `none` sandbox skips its `iptables-restore`; other modes apply only the difference in one transaction. The daemon warns at startup when `ipset` is missing (the egress allowlist needs it).
- `POST /sandboxes/claim` requires a `kling.sandbox.claim` or `kling.owner` label in `labels`.
- docs/benchmarks.md: kindling vs OpenSandbox 1.2.1 on EC2, with its caveats; the bench records KVM counters, the network pool and pause on fresh vs idle sandboxes.
- kling-sandbox gateway: the pool refills 300 ms after the last claim and 2 at a time, so refills no longer compete with sandboxes in use; requests that arrive during a refill round are no longer lost.
- Guest agent: `/resync` answers once entropy and clock are set and finishes machine-id, the generation file and process cleanup behind a gate that holds exec, files and sessions; `GET /resync` returns per-step timings.
- Creating from a snapshot clones the overlay and sets up the network in parallel, and skips the balloon stats PATCH when the golden snapshot is already at the idle interval.
- kling-sandbox gateway: the prewarmed pool keeps its TTL alive and replaces frozen machines (it froze after an hour and every create went cold); failed atomic claims are cleaned up by nonce, claimed machines with open egress are rejected, a daemon that stops announcing `sandbox-claim` falls back to two phases, and pool creation backs off after failures.
- kling-sandbox gateway: claims a warm sandbox with one atomic call when the daemon announces `sandbox-claim` (the two-phase claim with its fixed 50 ms wait stays only for older daemons), and refills the pool when a sandbox is claimed, with bounded parallel creation, instead of waiting for the 30 s tick.
- Creating a machine no longer re-hashes the base image after every jail hard link or removal (the `checks` phase, ~28 ms per creation on EC2).
- Copy-on-write store: concurrent clones no longer serialize on a global lock; XFS project ids are allocated in memory, quotas are set with `quotactl` (falling back to `xfs_quota`), free space is cached for 100 ms, and copy-mode disks are copied in-process keeping holes.
- Network setup keeps a pool of pre-mounted network slots (`KLING_NET_POOL`, default 16, 0 disables), enters the machine netns with `setns` instead of `ip netns exec`, and runs at most 4 full network mounts at a time.
- Sandboxes with `on_ttl=remove` no longer track dirty guest pages on restore; `KLING_RESYNC_TRACE=1` logs the resync connect/agent split.
- Restoring from a snapshot now writes the machine state to disk before taking a slot in the launch gate (still before the VMM exists), so the fsync no longer holds a slot.
- Launch gate: on nested hosts with 8 or more cores, NumCPU/2 boots run at once (up to 8) instead of 2; hosts with fewer cores keep 2. `KLING_MAX_PARALLEL_BOOT` still overrides it, and the daemon logs the value it picked.
- API client: requests over the local unix socket reuse connections instead of dialing one per request; `ssh://` endpoints are unchanged.
- Network setup checks the host firewall rules once per concurrent burst with a single `iptables-save`, and `iptables-restore` waits for the xtables lock itself (`--wait`, iptables 1.6.2 or later) instead of sleeping and retrying. `KLING_NET_TRACE=1` logs the timing of each setup step.
- kling-sandbox gateway: per-stage creation latency histogram (`kling_sandbox_create_stage_seconds{stage}`); cold creations from templates without a pool no longer list sandboxes, and the template snapshot is fetched by name instead of listing every snapshot.

### Fixed

- `kling mcp health` and `kling-mcp heal` only check that a golden without an MCP service starts, instead of marking it unhealthy every run, and their probe VM is removed when its TTL runs out instead of frozen with a full copy of the disk.
- the MCP gateway pool owner is a stored id (`-pool-owner` sets it), so changing `-listen` no longer orphans pool machines.
- kling-sandbox gateway: jS code contexts clear a finished run's timers and end on a failure outside any run.
- Shared folders: the guest no longer serves stale entries for up to 30 s after the host stops watching a path or a change notification is lost.
- A state.json torn by a host crash is recovered from the last settled copy instead of leaving the daemon in protected mode with no machines; cold-boot chown no longer follows links; a hung VMM after a cut commit delays daemon start by at most 10 s.
- kling-sandbox gateway: revoking an endpoint covers requests resolving the sandbox at that moment (they get 401); with several gateway replicas a revocation is retried until written and open connections in other replicas are cut within 5 s; sandboxes created with `env` use it in exec, processes, `/code` and `/shell`; `files/move` checks the source is gone.
- On macOS with kling-hv, the daemon refuses the 121st machine with a 507 that names the Hypervisor.framework cap (`KLING_HV_MAX_VMS`, default 120; warm ones do not count) and passes kling-hv's own 507 through as a 507 instead of a 500.

- Guest response caps follow the API contract (`Client.Guest` up to the daemon's body cap); a straggling resync second phase is marked per generation; pool machines carry their gateway's owner label and are swept only by it; a cut commit's template gets its volumes back.
- kling-sandbox gateway: JS code contexts survive unhandled rejections; `search` on a missing root is 404; `Range` past the cap is 416; `files/move` does not replace a target unless asked.

- Restart reconcile collects `created` machines whose VMM is gone (network and CPU cgroup released), resumes a cut commit's VMM on its own overlay instead of killing it, forgets MMDS secrets on delete, and tears networks down outside the lock.
- Guest agent: a second resync phase that outlives its deadline no longer cuts newer execs; large session environments no longer hang execs; execs fork outside the reaper lock; the origin check sees addresses added after boot. Orphaned `pool=true` machines are swept after a gateway restart.
- A restored copy whose guest never answers no longer holds the creation for 12 s: it is discarded and restored again once (`kling_restore_dead_copies_total`), and the failure diagnostics use the real VMM pid.
- Unexpected deaths of jailed VMMs log the `firecracker.log` tail, the last console line and the cgroup `oom_kill` count, and the launch gate backs off to half (minimum 2), recovering one step per minute.
- Daemon shutdown destroys the pooled network slots and stops their collector; expired slots are collected under the machine lifecycle lock.
- Guest agent: the `dns`, `service`, `procs`, `machine/start` and `share` routes also wait behind the resync gate; the second resync phase has a watchdog and recovers from panics; after a thaw that delivered the machine without setting its clock, exec waits up to 2 s for the background resync.
- Copy-on-write store: a `quotactl` marked broken is retried after a minute, and removing a machine forgets its idle-balloon mark.
- Guests no longer wake from freeze/thaw or golden restores with a stale clock when the agent is slow or cuts the connection: a cut connection counts as a failed resync, thaw retries it (long timeout, then in the background), the timeout grows with concurrent resyncs, and each failure logs vCPU and tap0 diagnostics.
- `POST /sandboxes/claim` takes the machine's lifecycle lock without waiting, revalidates the candidate and checks name, TTL and merged labels.
- Copy-on-write store: project ids are reused per file instead of leaking on every freeze/thaw, the in-process sparse copy is used only where holes are reliable, a transient `quotactl` error no longer disables it for good, failed seeding is retried, and the jail link-stable digest is trusted only for root-owned images.
- Restore: with a guest agent, the resync now waits up to 6 s for the guest network instead of failing after one retry. Under load (10-20 concurrent restores on a 4-core host) ARP took over 250 ms and creates failed with "the guest agent did not resync after the restore"; with the fix, 120 of 120 concurrent creates succeed.
- DNS resolver: waits up to 1 s for a port another resolver just released, so a live `kling egress set` no longer fails with "address already in use" on a busy host.

- kling-sandbox gateway: port ingress (`<port>-<id>.<domain>`) answered 502 against a real daemon: the daemon's tunnel and `/guest` only reach ports listed in the machine's `kling.ports` label, and the gateway never added them. It now merges the port into the label (capped at 16 per sandbox) before opening the tunnel; the port stays listed after the endpoint expires (sandboxes are ephemeral). The test daemon enforces the same rule.
- kling-sandbox E2B shim: `Process/Start` with `/bin/bash` (what every E2B SDK sends, as `-l -c CMD`) now runs through `/bin/sh` and uses bash only if `/bin/bash` exists, so `commands.run` works in images without bash; `ListDir` uses the gateway's `files?list=1` (any depth) and keeps `find -printf` as a fallback.
- `kling egress set` back to `allowlist` after `none` left the guest without DNS and
  without allowed destinations: the final `FORWARD` DROP is shared by both modes, so
  the live change kept it in place and the allowlist's DNS/ipset ACCEPT rules were
  appended behind it and never matched. The DROP is now removed and re-added last.
- Exec sessions lost their environment where `env -0` is not supported (BSD/macOS `env`, old busybox). The guest agent now dumps the environment itself (it re-executes its own binary with `KLING_ENVDUMP=1`), falling back to `awk` and then `env -0`.
- kling-sandbox gateway: the 429 for an exceeded quota when creating sandboxes (single or batch) now carries `Retry-After: 5`, declared in the OpenAPI spec like the 503 of a template being rebuilt; the SDKs expose it as `retry_after`.
- `kling sbx`: the `e2b`, `tenant` and `key` subcommands are declared in the extension manifest, so they appear in `kling sbx` help and in the docs command check.
- Helm chart `kindling-sandbox`: `gateway.stateDir.path` mounts the gateway's `-state-dir` (persistent tenants and keys) on an `emptyDir` or, with `gateway.stateDir.persistence.enabled`, on an optional PVC (kept on uninstall, or an existing claim); more than one gateway replica is rejected when it is set.
- kling-sandbox: the E2B shim and the HTTP ingress share one id-to-DNS codec (`internal/hosts`); the `<port>-<id>.<domain>` URLs are unchanged.
- Published ports: an `accept` error such as EMFILE no longer stops a TCP port for good; TCP connections (1024) and UDP flows (256, least recently used evicted) are capped per port.
- AI gateway: a client that stops reading a streamed answer no longer holds the replica; each write has a 30 s deadline.
- Template signatures: the startup migration to v3 no longer re-signs a v1 `meta.json` on a host that already moved to v2.
- `kling upgrade -rollback` (and the rollback of a failed upgrade) removes the signature migration markers that would reject the `meta.json` it puts back, so upgrading again re-signs those templates instead of refusing them all.
- Image digest cache: a base image is hashed again when its inode or ctime change, not only its size and mtime.
- MCP bridge (browser mode): when the shared Chromium dies, the sessions attached to it are closed so clients reconnect to a new one, instead of failing until they expire.
- MCP bridge (http mode): the shared server is no longer restarted at random with two or more MMDS secrets, nor restarted without them when MMDS doesn't answer.
- MCP bridge: a server request for a capability the client didn't declare (sampling, elicitation, roots) gets an error from the bridge at once instead of waiting for the timeout; carriage returns no longer split an SSE event.
- MCP gateway: a conversation pinned to a machine that died moves to another one on the next call (the daemon is asked at most every 15 s), instead of failing every `tools/call` for minutes; a call returns the real error.
- MCP gateway: when a bridge answers 404 for an isolated session, its machine is destroyed too; re-initializing an expired session on a full instance drops it so the next call can use a replica.
- Daemon `/guest`: small calls (up to 1 MiB) have their own memory budget, so large calls held by a slow guest no longer turn every call into a 429; a decoded request keeps only what stays in memory.
- Daemon socket: the last 64 connections are kept for admins, so tenants filling the connection limit no longer lock the admin out.
- Guest agent `GET /files`: only regular files are served; a FIFO no longer hangs the call and a device is no longer streamed with a wrong length.
- Daemon `/metrics`: a hung sample no longer blocks every scrape; they wait up to 5 s and get the previous sample.
- Warm pools: after a daemon restart, the copies of a template with an owner are readopted instead of left running orphaned while new ones are created.
- `kling save`: a template is marked as having no guest agent only when the probe is refused, not on a timeout; forks and graphs whose agent already answered are marked as having one, and saving without an agent now warns.
- Daemon restart: a VMM that never started a guest is no longer readopted as running (a cut thaw keeps its machine warm), and a snapshot copy that failed before being handed out is not readopted either.
- `kling compose down -v` only removes volumes labeled with its project and compose file, so it no longer removes another project's volume with the same name, even when that project is down; volumes from an older kling are left with a warning.
- `kling db rotate` takes a per-copy lock: two rotations of the same copy at once could leave the host with the other one's password.
- `kling db sql` keeps at most 10 000 rows (`-max-rows`, 0 = no row limit) and 64 MiB of values; the rest is read and dropped and the result says `truncated`. 500 000 rows of 100 bytes: 77 to 1.5 MiB retained.
- macOS: `kling doctor` also warns about a kernel or `min.ext4` with no release mark (downloaded before marks existed) instead of saying nothing.
- `kling cp` from a machine to a file fails when closing the file fails (a full disk or a network folder) instead of exiting 0 with a short file.
- `kling graph audit` exits non-zero when some node's log couldn't be read (it still prints the rest), and `kling doctor` fails when it couldn't list templates or images instead of skipping those checks.
- An interrupted `kling exec` exits with 130, like every other command, instead of 1.
- `kling image import -warm` removes its `<template>-warm` machine also when Ctrl-C lands while it starts, and commands clean up their temporary machines on SIGHUP (closing the terminal) as on Ctrl-C; `kling try` and `image import -warm` also on SIGPIPE (`| head -1`). The daemon and every other command ignore SIGPIPE from sockets, so a client that hangs up no longer shuts them down.
- `kling logs -f` no longer drops repeated lines and reads only what is new: `GET /machines/{ref}/logs` takes `offset` and `rotation` and answers with the next cursor in `X-Kling-Log-Offset`/`X-Kling-Log-Rotation`. Older daemons keep the old behaviour.
- `kling mcp connect`/`migrate -install`: patching a client config follows symlinks, keeps the first backup, keeps large numbers exact, rereads the file before a durable write and keeps its permissions.
- MCP gateway: pruning session owners no longer counts as use, so direct sessions expire and their microVMs freeze again; a tenant could end up stuck at its session cap.
- MCP gateway `/mcp/_all`: with the primary full, a conversation keeps using the replica it scaled out to instead of starting a new one (and losing its state) on every `tools/call`.
- MCP gateway: closing or reaping a `/mcp/_all` conversation closes its bridge sessions instead of leaving an orphaned MCP process per service.
- MCP gateway: a 404 from the bridge to a session's POST forgets the session, so it no longer counts against its instance and forces replicas.
- MCP gateway with several hosts: `/mcp/_all` applies the tenant's in-flight request quota.
- kling-bridge: requests a stdio MCP server sends mid-call (sampling, elicitation, roots) now reach the client over the call's SSE response or the session's GET stream, instead of being dropped or returned as the call's result.
- kling-bridge: a session whose MCP server died answers 404 and is forgotten, instead of a 502 on every request.
- kling-bridge: JSON bodies with line breaks are compacted before being written to a stdio server.
- kling-bridge: the shared HTTP MCP server and the shared Chromium are restarted when they die, instead of failing until `/reset`; in http mode the server now gets the MMDS secrets.
- Linux: after a firewall reload the daemon also restores the FORWARD rules and the `KL-ACCESO` rejects, waits for the xtables lock, and no longer takes a failed check for a missing rule.
- `POST /machines/{ref}/guest` has a memory budget for bodies in flight (1 GiB, and a per-tenant share): calls that don't fit get 429 before reaching the guest instead of running the daemon out of memory (8 parallel 100 MiB calls: 1.6-3.1 GiB of heap before, 0.7 GiB now).
- The daemon socket caps connections (4096 in total and, with an authz policy, 1024 per non-admin uid; extra ones get a 429), and a tenant can hold at most 64 exec, shell or file calls at once.
- `GET /events`: a tenant's stream is filtered before its buffer, so other tenants' activity no longer makes it drop its own events; with an authz policy, admins can't hold the last 64 streams.
- `run -from`: a copy whose agent does not resync is removed instead of left failed with its name, so retrying with the same `-name` works.
- Thaw: credentials are handed over without the request context (with a deadline and one retry), so a client that leaves no longer wakes the machine without its credential proxy.
- Gateway scale-out bursts: when a replica that sessions were waiting for fails to start (including a network timeout), they get its error instead of each retrying and starting another failing replica; a panic while building no longer leaves the replica counted forever.
- Postgres credential proxy: after a server rejects protocol 3.2, it is remembered per upstream for 10 minutes, so later connections dial once with 3.0 instead of twice.
- kling-hv: a snapshot whose vCPU registers could not all be read now fails instead of saving a machine that restores wrong.
- kling-hv: the frozen RAM file is cloned in a private directory and moved into place already 0600, so it is never readable with the golden image's mode.
- kling-hv: a snapshot that fails after writing the memory file no longer leaves that file behind.
- kling-hv: an interrupt line the GIC rejects is retried on the next vCPU exit, instead of waiting for another access from a device the guest is no longer touching.
- kling-hv: the vsock thread no longer spins at 100% when the host has data and the guest has no receive buffers.
- kling-hv: a vsock connection the host closed while the guest gave it no credit gives up its slot, so 64 of them no longer leave the VM without exec.
- kling-hv: a FLUSH to a read-only disk no longer issues `F_FULLFSYNC`.
- kling-hv: releasing balloon pages the guest inflates is rate-limited like the free page report, so one notify can no longer hold the balloon lock long enough to make a pause time out.
- Thaw: at most 4 memory preloads run at once, and a failed thaw stops its preload; in a storm of 16 thaws, preloads now read 256 MiB from disk instead of 1.4 GiB.
- Daemon restart: re-adopting a paused VMM resumes it and checks its dump seal without holding the manager lock.
- Daemon restart: a machine re-adopted in the middle of a thaw now gets the clock and entropy resync the thaw never sent.
- Linux: thawing a warm machine no longer scans all of `/proc`; it checks the known PID and the VMM socket first (0.64 ms to 0.02 ms per thaw with ~110 processes).
- `run -from` and fork: a copy whose guest agent fails the resync is retried once and then not handed over, instead of running with the snapshot's clock and random state.
- The memory of snapshots known to have no guest agent drops expired entries instead of growing with every fork.
- An extension that prints its manifest and exits 0 is no longer rejected (`WaitDelay expired`) because another process still held its output open, such as a child kling was starting at the same moment.
- `kling db branch` names a branch copy forked from its parent like one started from the golden (`db-<repo>-<branch>`), so two runs at once can't leave two copies; with an older kling it falls back to the daemon's name.
- Postgres credential proxy: a guest asking for protocol 3.2 now connects through pgbouncer older than 1.25, which rejects 3.2 with `08P01` instead of negotiating; the proxy retries once with 3.0. On macOS, with a kling-vz or kling-hv from this release.
- The kindling-operator container image builds again; it was not published for v1.0.0-rc.2.
- Built with Go 1.27.5, which fixes GO-2026-6859 (an HTTP/1 server crash in `net/http`) and GO-2026-7052 (in the HTTP/2 code of `net/http`).
- arm64 guest kernel: on an Apple M4 under kling-vz it no longer advertises `sve2`, `svei8mm` and `svebf16` without `sve`, so OpenSSL (and Python's `cryptography`) no longer die with `Illegal instruction`; SVE stays on hosts that have it. The kernel builder now applies `scripts/builders/kernel/patches/` (#183).
- `scripts/e2e-mac-release.sh` publishes `failure`, not an earlier run's `success`, when a test fails.
- The e2e-mac workflow fails when a manual run's `parts` names no test, instead of passing.
- MCP gateway: a burst of simultaneous sessions starts ceil(M / sessions per replica) replicas and waits for them, instead of one replica per session up to the cap and 503 for the rest (#318).
- `-type sigv4`: temporary STS keys (`ASIA…`) are rejected with a clear error instead of failing on every request.
- Credential proxy, SigV4: objects stored with a `Content-Encoding` (gzip, br…) reach the guest byte for byte instead of decompressed or as a 502.
- Credential proxy, SigV4: a body over 1 MiB without `x-amz-content-sha256` gets a 413 that says why.
- Credential proxy, SigV4: a presigned URL only signs the headers that are still sent, and an aws-chunked trailer is capped at 32 lines.
- A commit cut by a daemon restart no longer gets a machine started or thawed afterwards killed on the next restart.
- A pause that times out and whose resume the VMM rejects leaves the machine running instead of failing it ten minutes later.
- Pre-release versions compare as semver (`1.0.0-rc.2` < `1.0.0`, `rc.2` < `rc.10`): a release candidate no longer meets `min_kling 1.0.0`, and `kling plugin install` without `@tag` works on one.
- `kling upgrade` without `-tag` on a release candidate no longer downloads an older latest stable release only to refuse it; it says so and points to `-tag`.
- `go install …@v1.0.0-rc.N` reports its version instead of `dev`.
- MCP gateway: one SSE stream per session; the stream GET no longer wakes an instance or keeps an isolated session alive.
- MCP gateway: `/mcp/_all` only opens a session on `initialize`, and unknown service names no longer enter the saved popularity.
- kling-hv: a vsock connection whose control packet waited behind a busy one no longer stalls until something else wakes the device thread (a new dial could time out).
- kling-hv: when a net or vsock device thread stops, `/kling/stats` reports it in `devices_dead` instead of the VM staying `running` silently.
- kling-hv: every interrupt line update checks the GIC result; the UART no longer records a line as raised when it was not, and failures are logged.
- A restored copy of a golden snapshot frees the slots of commands and shells left running in it, even when their connection never closes.
- `kling db clone` reports how many text, JSON, XML, bytea or array columns without a rule were copied unchecked (`-strict` blocks them).
- `kling db rotate -resume` finishes a rotation that died after changing the database; `connect` and `sql` warn about it.
- `kling image refresh` and `kling image put` refuse (409) to change an image a template was saved from, and say how to rebuild it; images already up to date still report so.
- `kling mcp import -force` (and `kling mcp heal`) replace the template instead of deleting it first, so its template credentials survive and a failed import keeps the old one.
- Without a copy-on-write store, a machine's disk file cap is recorded once instead of being re-measured after each thaw or resume, and the watcher only stops the run it measured.
- The usage of read-write shares is saved every 2 s while the machine runs, so a daemon killed without draining no longer hands that quota back.
- `install.sh --skip-kling`: a prerelease kling (1.0.0-rc.2) no longer meets an extension's `min_kling` 1.0.0.
- On Linux, a failed probe of the e2fsprogs jail is retried after a minute instead of leaving e2fsck without a chroot until the daemon restarts.
- The example operator Deployment runs as non-root with a read-only root filesystem, no capabilities and no privilege escalation, and its image's base images are pinned by digest.
- A template is verified again on its next restore if one of its files changed while its integrity was being checked.
- The signature migration at daemon start retries on the next start when a template's meta.json could not be read, instead of marking the host as migrated.
- `kling volume rm` refuses (409) a volume that a stopped machine still has attached.
- The overlay watcher no longer wakes every second when no machine is running.
- rw shares: saving a file atomically (write a temporary file, rename it over the old one) gives the replaced file's bytes back to the quota, so editors, `git` and `npm` no longer end up in a false `ENOSPC`.
- rw shares: creating a file that already exists without `O_EXCL` no longer changes its mode and owner.
- Linux: each machine keeps at most 4096 open connections, so one guest can no longer fill the host's conntrack table; the daemon warns when `nf_conntrack_max` is too low for a few machines at that limit.
- Linux: listing the host's addresses (three times per create, once under the network lock) takes one netlink dump instead of one per interface: 155 ms to 6.7 ms with 500 interfaces.
- macOS: thawing a machine with credentials launches `kling-credproxy` while the VMM starts and no longer repeats the whole hand-over after loading; on an M4 the daemon's thaw goes from 47–49 to 41 ms (median), and its credential part has its own `creds` wake phase.
- macOS: a thaw whose credentials can't be handed over before loading (an `-upstream` name that does not resolve, a missing `kling-credproxy`) no longer fails; the machine wakes up without them and the credential domains fail closed, as when the later hand-over fails.
- Daemon shutdown cancels an image snapshot preparation and waits for it to remove its `kling-imgprep-*` machine, which used to survive with its VMM; it also logs how many machines keep their VMM running.
- macOS: `credproxy.log` is rotated like the console log.
- macOS: replacing a `kling-credproxy` that refuses this daemon no longer leaves the old one running with its keys when it closes the connection before the daemon can tell who it is.
- Removing a template forgets its integrity verdict.
- Shares: a FIFO on the host where a directory is expected no longer hangs listing, renaming or watching it, nor stopping or freezing the machine.
- Shares: when watching by polling, a directory without a snapshot is reported only when it changes, not every 2 s.
- Shares on Linux: two names of the same file are both watched; unwatching one no longer silences the other.
- Shares: change notices to a guest that does not read no longer pile up goroutines (at most one write waits), and on macOS one session watches at most 1024 paths so it cannot use up the daemon's 4096.
- Shares: a size close to the 64-bit maximum no longer overflows the quota check; it gets ENOSPC.
- kling compose: `up` no longer removes a machine of another project whose name collides (project `a` service `b-web` vs project `a-b` service `web`), and `up` and `down -v` refuse to go on when names collide.
- Graph health checks wait at least 100 ms between attempts, so a tiny `start_interval_ms` no longer floods the guest with execs.
- kling compose: a healthcheck over the daemon limits (Docker allows `retries: 120`) is capped with a warning instead of failing the whole compose.
- kling compose up: images are imported before the running project is removed, so a failed pull leaves it up; only images that need `-replace` wait until after.
- kling compose up: at most 8 imports and 4 template machines at a time, and the first failure stops the rest.
- Sandbox gateway: idle keep-alive connections are closed after 2 minutes and request headers are capped at 64 KiB.
- Sandbox pool: prewarmed sandboxes carry their snapshot version; after `sbx template rebuild` the old ones are removed instead of handed out, `sbx template rm` removes the free ones first, and one failing template no longer stops the refill of the others.
- Kubernetes operator: a resync pass makes one sandbox list request instead of one request per object, and objects lock one by one instead of all together.
- Kubernetes operator: with a host down, deleting an object whose sandbox is already resolved no longer stays in Terminating; the example Deployment uses `strategy: Recreate`.
- macOS: the 256 MiB budget for a VM's TCP buffers now holds: each connection's buffers are set on its endpoint and shrunk as connections arrive (512 live connections: 740 MiB before, 256 MiB now).
- kling-hv: CPU spent by the process while the VM is throttled no longer keeps it throttled; after each pause the VM runs at least one slice.
- Kubernetes operator: with a host down, a resync pass asks that host once instead of one request (and one list) per object.
- `kling phone mcp`: at most `-max-sessions` (4) sessions at a time; a request without a session reads at most 64 KiB; a phone that could not be removed is retried, a spare whose resume fails is removed, and on start the server removes the phones a previous run on the same address left behind.
- kling-hv: the vsock thread no longer spins at 100% when a control packet is waiting for a receive buffer and another connection has data.
- kling-hv: a FLUSH with no writes since the previous one no longer issues `F_FULLFSYNC` (300 of them: about 1.2 s to 2.5 ms on the host).
- macOS DNS: a UDP answer with another transaction id is ignored while waiting for the right one, instead of answering the guest with SERVFAIL.
- kling-hv: stale `.khv-clon-*` directories left by a killed snapshot (each holding a full copy of guest RAM) are removed by the next snapshot.
- macOS networking: the netstack TCP buffers of a VM share a 256 MiB budget (512 open connections could hold up to 7 GiB of host memory), and DNS answers over 4 KiB are not cached.
- kling-hv: the CPU cap charges the whole process, not only the vCPU threads, so disk, network and vsock work count too (cpu_pct=10 with a direct-I/O read loop: 45% to 12% of a core).
- Linux: a host firewall repair that fails halfway is redone in full on the next check instead of leaving the INPUT drops without their accepts; a reload that deletes the `KL-ACCESO` chain no longer blocks every start and thaw until the daemon restarts.
- Linux: `iptables-restore` in a machine's namespace retries while the xtables lock is held, and the remaining `iptables -S` calls wait for it.
- Stop and remove ask the guest to stop its service before cutting its live shared folders, so what the service writes on shutdown reaches the host.
- Stop, freeze and remove wait at most 5 s for live shared folders to close, so a host folder on a hung NFS or SMB mount no longer hangs them.
- Linux: after an atomic save on the host (write aside, rename over) of a file the guest watches, later changes to it reach the guest again; the watch stayed on the old inode while anything held it open.
- macOS: a shared-folder session that watches more than 1024 paths, or finds the daemon out of watch descriptors, polls the rest every 2 s (up to 4096, as on Linux) instead of silently dropping them; it is logged once per session.
- Linux: a copy of a template given live shared folders (run -from with shares, sandboxes) gets the 256 MiB/s network floor instead of the 16 MiB/s left in its snapshot (1 GiB through a rw share: 17 to 58 MB/s writing, 17 to 87 MB/s reading, the same as a cold boot).
- The 256 MiB/s network floor for machines with live shared folders no longer overrides a lower `daemon.net_mibps` (or `KLING_NET_MIBPS`) set on purpose.
- `kling db`: reset, undo and rm of branch copies take the repo lock, an orphan branch copy left in `preparing` is rebuilt, a ready spare left running is frozen, and SIGHUP cancels like Ctrl-C.
- Scheduler: reaper and eviction freezes are bounded and skip reserved instances, a failed thaw moves on to the next machine, and the isolated sweep only removes its own gateway's machines.
- Shared folders (guest): FUSE interrupts are answered, read-only calls are retried once after a cut, the cache is invalidated on reconnect, nodes with open handles are never evicted, and a lost exit status is an error instead of exit 0.
- Published ports are restored one by one and retried when they cannot be reopened; an empty SigV4 body keeps `Content-Length: 0`.
- kling-sandbox gateway: a hung host no longer stalls placement (hosts are probed in parallel) and ingress caches missing ids briefly.
- aigw: agreement counts distinct teachers; a microVM task with its own thresholds escalates with candidates.
- kling-bridge reclaims idle sessions at the cap only when the cap is 1; `kling mcp heal` keeps `-isolation` when reimporting.

### Security

- kling-bridge outside a microVM rejects non-loopback Host/Origin (403) and non-JSON POSTs (415), `/reset` included (`KLING_BRIDGE_ALLOWED_HOSTS` allows more); aigw feedback takes scalar fields only, skips over-long lines, hash capture writes no fields and feedback text must match the captured sha256; `kling db golden build -super-step` removes its work directory before freezing (rebuild older goldens); release builds run without the Go cache or persisted checkout credentials.
- Image import verifies each layer's diff_id against its decompressed content; the ext4 reader rejects hostile images (deep extent trees, huge directories or symlinks, short inodes, oversized block counts) without panicking or exhausting memory; registry credentials go only to the registry's own host or a known token service (no shared-suffix realms such as *.azurecr.io; a self-hosted GitLab with its token service on another host needs it allowed).

- `install.sh` refuses an unsigned 0.x resolved as "latest" (pin it with `KLING_VERSION`), verifies `SHA256SUMS.sshsig` with `ssh-keygen` when `minisign` is missing, and says plainly when only a sha256 and self-check were possible; `kling up -install` refuses a binary that non-root users can write.
- kling-sandbox gateway: revoking an endpoint is atomic and closes connections already open through it (WebSocket included); `clone_from` counts against the volume quota; volumes use an 8-byte tenant prefix; guest `Set-Cookie` loses its `Domain`.
- Mac: the daemon hands the VMM its files by descriptor opened with `O_NOFOLLOW`; `kling-vz` and `kling-hv` are signed with hardened runtime and `kling-hv` is built with a stack protector.
- Machines' DNS allowlist check and ipset seeding happen under the same lock; narrowing egress cuts only flows the guest originated; host conntrack cleanup runs only when a link existed.

- Machines only accept new flows originated by the host on their veth; narrowing egress and teardown also clear the host's conntrack entries; the allowlist is rechecked before seeding the ipset; blocked DNS names shown to the operator are restricted to `[a-z0-9._-]`.
- Responses that originate in a guest agent are size-capped end to end: the daemon's process and session forwarding returns 502 above 1 MiB and `api.Client` fails with `ErrResponseTooLarge` (16 MiB generic, 1 MiB process and session lists, 8 MiB file listings).

- Network setup retries interrupted netlink address dumps and never assigns a /30 subnet when the dump fails, so two machines can no longer end up sharing a subnet (and one machine's exec, resync or credentials reaching another's agent).
- The launch gate no longer backs off for VMM deaths of already-delivered machines or for repeated dead copies from a single origin, so a guest that reboots itself in a loop cannot hold the gate down for everyone.
- `kling ai serve -listen … -no-auth` refuses (403) requests whose `Host` or `Origin` is not loopback, and every `POST` must be `application/json` (415).
- MCP gateway: the "types repaired" log line no longer includes the tool's arguments, only its name and size.
- `POST /graphs/{ref}/snapshot`: a template name already in use gives a neutral 409 that no longer confirms another tenant's template or how to remove it.
- `kling compose up` passes the services' environment to `image import` through a pipe instead of a temp file, and a multi-line value no longer puts the rest back on the command line; SIGHUP now cleans up like Ctrl-C.
- `kling db ask`: the read-only role gets `SELECT` on the application schemas instead of `pg_read_all_data`, which also read `pg_authid` and other protected catalogs; existing roles lose it. `sqlguard` also rejects `ts_stat`, `ts_rewrite`, `crosstab`, `connectby`, the `*_to_xml` dumps and those catalogs.
- `kling db sql`: control characters in cells, column names and command tags are replaced before they reach the terminal.
- `kling db ask` with opencode: the model gets no tools (a deny-all agent, user MCP servers off), checked with opencode before the prompt is sent; if it cannot be checked, it refuses. The child no longer gets `KLING_*` or `PG*` variables.
- `ssh://` hosts: the destination goes after `--` and one starting with `-` is refused, so it can't be read as an ssh option (`KLING_HOST`, contexts, `kling up`).
- Go client (`pkg/api`): machine, volume, snapshot and image names are escaped in request paths, and the client doesn't follow redirects, so a name with `/` or `..` can't reach another route with the caller's token.
- `kling mcp import`/`link`/`ls -v`/`show`/`connect`/`migrate`: server names, tool names and descriptions from an MCP server are printed without control characters.
- `install.sh` requires a signed release when it picks the latest one, even a 0.x; an unsigned 0.x installs only when asked for with `--tag`. It runs only once fully downloaded, and curl only talks https.
- `install.sh`: wget is only used with `--https-only`, and a download cut inside the last line no longer runs the installer without its arguments.
- The daemon only takes a process as a machine's VMM if it belongs to the daemon's user or the service user: a matching command line from another user is no longer adopted or killed.
- The VMM cgroup caps swap at a quarter of `memory.max`, instead of letting a VMM put as much again in swap.
- Sandbox gateway: the tenant total memory limit counts a sandbox without `mem_mib` as the daemon's 256 MiB and counts graphs, and fails closed when a host that answers its health check can't list.
- Release workflow: the release job only downloads the asset artifacts by name, and the Homebrew tap job checks the `SHA256SUMS` signature before trusting it.
- Linux: the host drop of new connections to a machine's agent from outside the host (LAN, bridged containers) is now in mangle PREROUTING, ahead of the FORWARD accepts Docker, ufw or libvirt insert.
- Linux: if the host firewall rules can't be installed (for example an iptables without `--suppl-groups`), machines don't get a network until they are; the daemon retries before each start instead of carrying on with a warning. Without `--suppl-groups`, only the primary group is allowed.
- Linux: a root daemon no longer lets members of group 0 reach the machines' agent, and drops its own stale permissions from `KL-ACCESO` when the socket owner changes.
- The pre-warmed pool labels (`kling.pool`, `kling.pool.ready`) are rejected in fork and graph nodes too, and on restart the daemon only re-adopts pool copies restored from that template with no owner.
- With an authz policy, a tenant's graph can't carry daemon-set fields (`id`, `fork_of`, ...), and a graph name taken by someone else gets a neutral 409.
- After a daemon restart, a template copy caught before its resync is stopped and marked failed instead of being re-adopted as running with the template's clock and random state.
- Template copies are no longer delivered without a resync when the agent resets the connection: only a refused connection counts as "no agent", and templates saved with the agent listening (`con_agente`) never skip it.
- Template signature v3 also covers `sin_agente`, `con_agente` and `share_wait` (`meta.json` schema 5; older klings refuse these templates). At start the daemon re-signs v1/v2 templates, adding the image digests older ones lacked, and then rejects v2 metas put back from a backup.
- macOS: the credential proxy runs in its own sandboxed, hardened-runtime process per machine (`kling-credproxy`, installed next to `kling-vz`), so the real keys are no longer in the process that runs the guest's network stack; with an older `kling-vz` or `kling-hv` the daemon keeps the previous model (#80).
- With an authz policy, `host_ports` and `nested` are admin-only for new machines, like volumes and shares.
- With an authz policy, tenants can no longer set `upstream`, `upstream_tls` or `tls_server_name` on a credential.
- MCP gateway: `-tls-cert`/`-tls-key` serve HTTPS, and plain HTTP outside loopback is refused unless `-insecure-listen` is given. The packaged systemd unit passes `-insecure-listen` to keep working.
- The guest agent's host-only routes accept TCP only from the host side (the default gateway or the default route); a container on a bridge network inside the guest gets 403.
- `kling db`: with a password set, the Postgres client refuses a server that accepts the login without asking for it.
- `kling db clone` and `kling db slice` stop before masking when the source has triggers or rules set to `ENABLE ALWAYS` or `ENABLE REPLICA`.
- State backups (`.vN.bak`) are written 0600, and the state root, `machines/` and `images/` are no longer readable by other users (0750).
- `kling template rm` deletes the template's credentials; a new template with the same name no longer inherits them.
- macOS: connections to MMDS and to the credential proxy on the gateway count toward the guest's 512 TCP flows; past that they get a RST instead of holding VMM memory without a limit.
- macOS: DNS queries forwarded upstream carry a random transaction ID instead of the guest's, as on Linux.
- Rotating or removing a credential also rewrites the credential store's `.vN.bak` copies, so `kling upgrade -rollback` no longer brings back the old one.
- An interactive shell whose client stops reading is cut after 2 minutes, in the daemon and in the guest agent, instead of holding one of the guest's 8 shell slots.
- `kling-phone view -open` hands the browser a private redirect file instead of putting the wall's secret URL in the opener's argv.
- With an authz policy, publishing ports (`publish` on a new machine and `POST /machines/{ref}/publish`) is admin-only.
- An image builder that leaves a background process holding its output, or hits the 15-minute limit, no longer holds the build locks until the daemon restarts: its whole process group is killed, and only the last MiB of its output is kept.
- `GET /events` is capped at 256 streams (16 per tenant, 429 beyond) and cuts a client that stops reading after a minute.
- With an authz policy, sandbox, graph node and fork requests classify every field like `RunRequest` does; an unclassified one is admin-only, and tenants can't set a node's `machine_id` or `state`.
- `daemon.require_e2fs_jail on` makes e2fsck, resize2fs and debugfs fail instead of running without their full jail (default off).
- macOS: the daemon only launches `kling-credproxy` next to its own VMM binary, not next to whatever program answers on the machine's VMM socket.
- kling compose: variables are interpolated after parsing, per value, so a value with ` #`, `: ` or a newline no longer gets cut or adds keys; `image:` must be an image reference.
- kling compose up: service environment values reach `kling image import` through a temporary `-env-file` instead of its command line.
- The `.xz` decoder (Debian indexes and `.deb` packages) no longer panics on malformed filter properties or out-of-window distances, caps the dictionary at 64 MiB and allocates the window as it fills; a decompressed `Packages.xz` is capped at 1 GiB.
- OCI pulls reject manifests with more than 1024 layers or whose declared layer sizes overflow the size limit, before downloading any blob; the unpacked-size check in the oci builder no longer overflows either.
- Image layers with sparse files (`GNU.sparse.*`) are rejected when building the ext4 tree, as the reader of local `docker save` and OCI layout archives already did.
- Sandbox gateway: the per-sandbox memory limit checks the effective size (the template snapshot when `mem_mib` is 0), and a tenant's live sandboxes can have a total memory limit (`-max-mem-total-mib`, 7th field of `KLING_SANDBOX_TENANTS`; off unless set).
- Sandbox gateway: tenant tokens must be at least 16 characters and unique across tenants; `/v1/health` no longer reports the host count.
- Kubernetes operator: it only renews or deletes the sandbox in `status.id` when it carries the object's UID, and rejects ids that are not `host/machine`.
- `kling phone view` and `kling phone mcp` refuse a non-loopback `-listen` and only answer loopback connections; a loopback `Host` header is no longer enough.
- Linux: the daemon checks the host firewall rules every 10 s while it has machines with a network, and before a thaw that keeps the frozen network, so a firewall reload no longer leaves running machines without them until another machine starts.
- Linux: the `KL-ACCESO` jump in OUTPUT and the agent drop in mangle PREROUTING are put back first in their chain when another firewall inserts above them.
- Linux: the group 0 permission without `--suppl-groups` left by older versions is removed from `KL-ACCESO` too.
- Credential proxy: with `-allow-request` rules on a domain, method and path rewrite headers (`X-HTTP-Method-Override` and similar) are stripped.
- kling-sandbox gateway: a public port stops being served once its tenant is deleted; guest paths over 4096 bytes are rejected (400).
- The ext4 reader detects directory cycles, caps directory bytes and file size, and reads guest-written ext4 with a 30 s deadline; symlink targets and debugfs paths are validated.
- OCI: a loopback token realm is accepted only from a local registry; `-run-as` users resolving to uid/gid 0 are rejected; `mcp image` chroot commands run with a fixed `PATH`; the `mcp add` remote import ssh command is quoted.
- aigw: the audit sample is keyed with a gateway secret instead of the text hash.

### Changed

- `pkg/api`: `CreateVolumeRequest` gains `Labels` (a map), so the struct is no longer comparable with `==`; set fields by name as before.
- Compose project and service names over 24 characters end in a short hash instead of being cut, so two long names no longer become the same project; a project an older kling started is still found by `down` and `up`.
- MCP gateway `/mcp/_all`: up to 16 idle connections per guest (was 2), so concurrent tool calls stop redialing, and tool results are written without being re-encoded.
- Linux: setting up a machine's network runs 11 processes instead of 23 (`ip -batch`, one `sysctl`, no teardown when there is nothing): 46 to 20 ms in the lab.
- `kling plugin install` streams the asset to disk while hashing it instead of holding it (up to 512 MiB) in memory.
- exec, shell and file calls probe the guest agent once per VMM lifetime instead of on every call (a loopback connect is ~45 µs; the check that replaces it, ~40 ns); a failed call to the agent makes the next one probe again.
- `/metrics` reuses a sample for 1 s, and concurrent scrapes share one (50 parallel scrapes: 50 samples before, 1 now).
- Thaw and `run -from` release the launch gate once the snapshot is loaded instead of after the resync (gate held 294 -> 36 ms per thaw with a 200 ms resync).
- Thaw retires the memory dump seal while the VMM spawns, with one fsync fewer (5.4 -> 3.9 ms on an M4, now overlapped).
- Concurrent `run -from` hash a golden image once, and the daemon precomputes golden image digests at start (8 cold copies over 256 MiB: 164 -> 22 ms).
- `state.json` is serialized per machine and in parallel (1000 machines: 1.4 -> 0.7 ms per write, same bytes).
- The watcher scans for orphan directories, and `volume rm` deletes the file, outside the global lock (lock held 3.7 ms -> 0.2 us with 1000 templates).
- kling-hv: `KLING_HV_AVISOS=1` also logs vCPU exits, timer exits and trapped WFIs (measured on an M4: none trapped while idle, so the 2 ms WFI fallback never runs).
- Templates record and sign the digest of the image (and base layer) they were frozen over, and do not restore if it changed (`meta.json` schema 4; older klings refuse these templates).
- A machine's overlay size cap is set when its disk is created, and a machine from an older daemon gets it from its disk size or its template instead of from what its overlay measures at the watcher's first look.
- Image file uploads from the daemon's lib directory (`from_host`) copy the file opened once and checked, instead of checking a path and reopening it.
- Live shares: the directory listings kept to report host changes are capped per session and shared between names of the same directory, so a guest can no longer grow the daemon's heap through a rw share.
- Machines that mount the same host folder rw (graph `share` edges, or two `-share` of one directory) now spend one quota instead of one each.
- The Firecracker balloon statistics are read with a 64 KiB limit.
- Linux: only root, the daemon and whoever can use its socket can open connections from the host to a machine's guest agent (port 8080) or to the host side of its link; other local users get a refusal, and the agent is closed to forwarded traffic from outside the host.
- Sandbox gateway: a sandbox can't ask for more `mem_mib` or `vcpus` than its tenant's limit (`KLING_SANDBOX_TENANTS` fields 5 and 6; otherwise `-max-mem-mib` 4096 and `-max-vcpus` 4).
- `kling sbx` and kindling-operator no longer send their Bearer token along a redirect to another origin.
- Sandbox gateway: concurrent creations can no longer exceed a tenant's `max_sandboxes` when one finishes while another is counting.
- kindling-operator: a create whose answer is lost no longer leaves a second sandbox; each one carries the object's UID (`k8s-uid`) and is adopted, and deleting an object whose status was never written removes its sandbox.
- kindling-operator: the projected ServiceAccount token is re-read every minute and after a 401, so a rotated token no longer means 401s until the pod restarts.
- `kling db ask`: a number glued to a keyword (`1INTO`) is rejected instead of hiding the keyword from the filter.
- MCP gateway: `/mcp/<service>` (and the multi-host router's `/mcp/_all`) only opens a session on `initialize`, and a tenant can hold at most 256 open sessions (429 beyond that).
- MCP gateway with `-no-auth`: requests whose `Host` or `Origin` is not loopback get a 403, so a web page can't reach it through DNS rebinding or a cross-origin POST.
- MCP gateway: the guest's answer to the DELETE of an isolated session is capped at 64 KiB and 30 s.
- MCP gateway: a slow `initialize` in one `/mcp/_all` conversation no longer blocks every `tools/call` to that service from other conversations (the lock is per conversation now), and connecting to a guest times out after 3 s.
- rw shares with a quota: writes that grow different files no longer wait for each other; only writes that grow the same file are serialized.
- Machines with shares started through the API (gateway, sandbox) get at least 256 MiB/s of network, as `kling run -share` already did.
- Shared folders watched by polling no longer re-read every watched directory each 2 s when its date has not changed (100 directories of 500 entries: 22 ms to 0.21 ms per poll on Linux, 71 ms to 0.2 ms on macOS).

#### Behaviour changes

- kling-sandbox gateway: `DELETE /v1/tenants/{id}` returns 409 (with counts) while the tenant still has sandboxes, graphs or volumes; `?force=true` destroys them first; 503 if a host cannot be listed.
- kling-sandbox gateway: `files/replace` caps the file and the result at 8 MiB (was 64 MiB) and allows 4 concurrent calls per tenant (429 beyond).
- kling-sandbox gateway: in `/v1/metrics` a non-admin tenant sees only its own machine and shell series; operator series (creations, warm pool, hosts) are admin-only.
- `kling ai serve`: `/metrics` requires the main token; tenant tokens get 403.
- Credential proxy: rotating or removing a Postgres or MySQL credential cuts the sessions open with it.
- `kling db branch -switch` gives up after `KLING_DB_SWITCH_TIMEOUT` (60 s by default, 0 = no limit) instead of hanging the checkout.
- `kling db role -login -rm` (and undoing a failed `-login`) gives the role back its previous LOGIN and password and cuts the sessions of the new one.
- `kling db fork` of a branch copy no longer inherits its repo and branch labels.
- `run -from` claims from the warm pool only when every other request field is zero; with `defaults.cpu_pct` set and a template without its own CPU ceiling it now takes the cold path.
- Releases >= 1.0 need the `e2e-mac/kling-hv` commit status (the job's check run no longer counts), checked again by `release.yml` before signing; the Linux release e2e boots the published kernel and `min`; the release-path Mac e2e is strict (any skip fails it), so the Mac needs psql, git and the Postgres golden.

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

[Unreleased]: https://github.com/juan52878911/kindling/compare/v1.0.0-rc.2...HEAD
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
