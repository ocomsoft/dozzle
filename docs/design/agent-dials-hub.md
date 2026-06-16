# Exploration: inverting the agent/hub connection (agent dials the hub)

Status: exploration / RFC. Nothing here is implemented. The goal is to answer
"why would we flip the direction, and what would it take?"

## TL;DR

Today the **hub** (the main Dozzle server) dials **agents**. Inverting it so the
agent dials the hub is attractive for a few reasons, but the strongest is
**security: it removes the agent's inbound listening port entirely.** The
others are NAT/firewall traversal and dynamic registration. It is not a new idea
for this codebase: the Dozzle **Cloud** client already works exactly this way
(Dozzle dials out to Cloud and serves requests over one persistent bidirectional
gRPC stream). So we already have a working pattern to copy.

The cost is that the hub gains per-agent connection state, an inbound auth story,
and we have to multiplex many logical RPCs (logs, stats, events, exec) over a
single stream instead of opening a fresh HTTP/2 stream per call.

## How it works today (hub -> agent)

- The hub is the gRPC **client**; the agent is a passive gRPC **server**
  listening on `:7007`.
  - Hub dial: `agent.NewClient` -> `grpc.NewClient(endpoint)` in
    `internal/agent/client.go`.
  - Agent serve: `agent.NewServer` + `net.Listen("tcp", ":7007")` in
    `internal/agent/server.go` and `internal/support/cli/agent_command.go`.
- The agent exposes ~16 RPCs in `protos/rpc.proto`, all initiated by the hub:
  unary (`ListContainers`, `FindContainer`, `HostInfo`, `ContainerAction`,
  `UpdateNotificationConfig`, ...), server-streaming (`StreamLogs`,
  `StreamStats`, `StreamEvents`, `LogsBetweenDates`, `UpdateContainer`, ...),
  and bidirectional (`ContainerExec`, `ContainerAttach`).
- Security is symmetric mTLS with one shared cert embedded in every binary
  (`shared_cert.pem` / `shared_key.pem`, see `internal/support/cli/certs.go`).
  The agent uses `tls.RequireAndVerifyClientCert`; the hub uses
  `InsecureSkipVerify: true` so it can dial bare IPs.
- Discovery is hub-driven:
  - Server mode: a static `--remote-agent` / `DOZZLE_REMOTE_AGENT` list, retried
    on demand by `RetriableClientManager` (`internal/support/docker/retriable_client_manager.go`).
  - Swarm mode: the hub resolves `tasks.<service>` via DNS and dials each
    replica on `:7007` (`internal/support/docker/swarm_client_manager.go`).

Networking assumption: **the hub must be able to open an inbound TCP connection
to every agent on 7007.** Agents never dial out.

## Why invert it

Reasons the reversed model is appealing, roughly in order of impact:

1. **No inbound listening port on agent hosts (security).** This is the serious
   one. See the dedicated section below. An agent that only dials out exposes
   nothing to listen on, removing a whole class of "exposed `:7007`" failures.

2. **NAT / firewall traversal.** If an agent runs on a home server, a laptop, a
   small VPS behind a cloud firewall, or any network where you cannot open an
   inbound port, the hub simply cannot reach it today. If the agent dials out
   instead, it only needs outbound 443, which almost everyone already allows. The
   hub needs exactly one reachable address. This is tightly linked to #1: the
   common workaround today is to port-forward `7007` to the internet, which is
   exactly the exposure that makes #1 dangerous.

3. **Dynamic registration / autoscaling.** Today adding a host means editing the
   hub's `--remote-agent` list (or relying on swarm DNS). With dial-in, a freshly
   booted agent registers itself by connecting. Spin up 10 nodes, they show up;
   tear them down, they disappear. No hub reconfiguration, no restart. Good fit
   for ephemeral/edge fleets where the hub has the stable address and agents have
   dynamic IPs.

4. **Cleaner story for hosted/multi-tenant setups.** "Many remote machines phone
   home to one control plane" is the standard SaaS agent shape. It is also
   literally what Dozzle Cloud already is (see below), so inverting agents makes
   the two models converge.

### Security, concretely: why the listening port is the real problem

The agent's default transport security is weaker than it looks, and the asset
behind it is high-value. Three facts compound:

1. **The mTLS key is effectively public.** The official images embed a single
   shared `shared_cert.pem` / `shared_key.pem`, written from CI secrets at build
   time (`.github/workflows/deploy.yml`), identical in every `amir20/dozzle`
   image. The agent requires a client cert (`tls.RequireAndVerifyClientCert`),
   but since every copy of Dozzle holds the same key, that check only proves the
   peer is _a Dozzle binary_ — which an attacker also runs. The project's own
   docs concede this (`docs/guide/agent.md`): "if Dozzle is exposed externally
   and an attacker knows exactly which port the agent is running on, then they
   can set up their own Dozzle instance and connect to the agent." Custom certs
   (`--cert` / `--key`) restore real authentication, but they are opt-in and most
   deployments never set them.

2. **The asset behind the port is root-equivalent.** The agent holds the Docker
   socket. Anyone who reaches `:7007` with the public key can read every
   container's logs, and via `ContainerExec` / `ContainerAttach` (and container
   actions, when enabled) run commands inside containers — which on most hosts is
   a path to host root.

3. **NAT pressure pushes people to expose it.** Because the hub must reach the
   agent inbound, users behind NAT routinely port-forward `7007` to the public
   internet. That turns the weak default auth in (1) into remote code execution
   per (2).

So today the agent's safety rests almost entirely on _network isolation_ — keep
`7007` off untrusted networks. That is a fragile control: it is one careless
port mapping or firewall rule away from full compromise, and the in-band auth
does not save you when it fails.

Inverting the direction removes the root cause rather than mitigating it. A
dial-out agent has **no listening socket at all**: nothing to port-scan, nothing
to firewall per host, no way to "accidentally expose" it. Authentication moves to
the hub's single inbound endpoint, where it can be a real per-agent token or
client cert (issued and revocable), instead of a shared key baked into a public
image. Defense in depth becomes the default instead of an opt-in.

The honest counterpoint, i.e. why it is hub->agent today, is that the current
design is genuinely simpler:

- The hub holds the full inventory up front and drives everything with plain
  request/response RPCs. Agents are stateless and hold no knowledge of the hub.
- Each logical call gets its own HTTP/2 stream for free, so concurrency and
  backpressure are handled by gRPC, not by us.
- Swarm discovery via DNS is trivial and needs no agent-side registration or
  tokens.
- There is no "who is allowed to connect to me" problem, because nobody connects
  to the hub.

So inverting trades operational simplicity (works great inside one trusted
network / swarm) for reach and dynamism (works across NAT and for fleets).

## We already have this pattern: Dozzle Cloud

`internal/cloud/client.go` + `protos/cloud.proto` is a complete, production
implementation of the inverted model, just pointed at Cloud instead of a hub:

- Dozzle is the **client** and dials out: `grpc.NewClient(target)` to
  `agent.doligence.dozzle.dev:443` (or `AGENT_URL`).
- One bidirectional stream carries everything:
  `rpc ToolStream(stream ToolResponse) returns (stream ToolRequest)`. The
  **server pushes requests down**, the **client sends responses up** — exactly
  the shape we need for "hub pushes a ListContainers request down to an agent."
- Requests and responses are correlated with a `request_id`, and unsolicited
  pushes (log batches) use an empty `request_id`.
- Concurrency is bounded with weighted semaphores (5 tool calls, 10 log
  streams), in-flight streams are tracked in a `sync.Map` keyed by `request_id`,
  and there is an explicit `CancelStream` request.
- Reconnect is exponential backoff with jitter (1s -> 30s), resets on success,
  and stops permanently on `PermissionDenied`.
- Identity travels as gRPC metadata (`x-api-key`, `x-instance-id`).

The takeaway: an "agent dials hub" feature is mostly a re-targeting of this code,
swapping the tool-call vocabulary for the existing agent RPC vocabulary.

## Sketch of an inverted design

A possible shape, reusing as much existing code as possible:

1. **New transport, same service semantics.** Add a hub-side gRPC server with a
   single bidi RPC, e.g.

   ```proto
   service HubService {
     rpc AgentLink(stream AgentToHub) returns (stream HubToAgent);
   }
   message HubToAgent { string request_id = 1; oneof type { /* the existing
     AgentService requests: ListContainers, StreamLogs, ContainerAction, ... */ } }
   message AgentToHub { string request_id = 1; oneof type { /* responses + a
     RegisterAgent hello + unsolicited events */ } }
   ```

   The agent dials the hub, sends a `RegisterAgent` hello (host id, name, group,
   version, capabilities), then serves `HubToAgent` requests the same way
   `internal/cloud/client.go` serves `ToolRequest` today.

2. **Map streaming RPCs onto frames.** `StreamLogs`/`StreamStats`/`StreamEvents`
   become a request that yields many `AgentToHub` frames sharing one
   `request_id`, terminated by an end marker, cancellable via a `Cancel`
   request. This is the cloud `stream_logs` + `CancelStream` pattern.

3. **Keep the hub's internal interfaces.** The hub already talks to agents
   through the `ClientService` abstraction
   (`internal/support/docker/`). A reverse-connected agent can be wrapped as
   just another `ClientService` whose method calls serialize a `HubToAgent`
   request and await the matching `AgentToHub` response. Most of the hub above
   the manager layer would not change.

4. **Registry replaces the static list.** Instead of `RetriableClientManager`
   dialing endpoints, a registry accepts inbound `AgentLink` streams and
   adds/removes `ClientService` entries as agents connect/drop. The existing
   `SubscribeAvailableHosts` / `update-host` SSE plumbing already handles hosts
   appearing and disappearing, so the dashboard side mostly works as-is.

5. **Auth.** mTLS with the shared cert still gates who can connect, but since the
   hub now accepts inbound connections from anywhere, it should also require a
   per-agent token (or rely on the shared cert as the bootstrap secret, as today).
   Reuse the metadata approach from the cloud client.

## The hard parts (don't hand-wave these)

- **One stream vs many.** Today every call gets an independent HTTP/2 stream.
  Collapsing onto a single bidi stream means we own multiplexing, ordering, and
  fairness. A noisy log stream must not starve a `ListContainers`. The cloud
  client handles this with separate semaphores and per-request goroutines; we
  would need the same discipline, plus attention to HTTP/2 flow control so a slow
  consumer on one logical stream does not block the whole connection.
  - Alternative that sidesteps it: reverse-tunnel the existing gRPC. The agent
    dials the hub and establishes a multiplexed session (e.g. yamux) over which
    the hub runs the _current_ `AgentService` client unchanged. That keeps
    per-call streams and reuses all 16 RPCs verbatim; the only new code is the
    tunnel handshake. Worth prototyping before committing to a bespoke framing
    protocol.

- **Backpressure.** High-volume stats/log fan-in from many agents into one hub
  process needs bounded buffers and drop/slow policies. Cloud only streams one
  instance's data; a hub aggregates the whole fleet.

- **Hub becomes stateful and a single inbound target.** It must track live agent
  connections, dedupe agent IDs (the current code already warns on duplicate
  host IDs), authenticate inbound agents, and decide availability semantics
  ("missing" now means "hasn't dialed in", which is harder to distinguish from
  "never existed").

- **Replicated hubs.** If the hub is HA/replicated, an agent's single outbound
  connection lands on exactly one replica. You then need shared state or routing
  so a browser hitting replica B can reach an agent pinned to replica A. The
  current pull model has the same issue but it is easier to reason about.

- **Swarm.** Swarm discovery currently leans on the hub dialing `tasks.<svc>`.
  An inverted model would have swarm agents dial a service VIP instead, which is
  fine, but it is a different mechanism to build and test.

## Suggested path if we pursue it

Make it **additive, not a replacement**:

1. Keep hub->agent exactly as is (it is the right default inside a trusted
   network or swarm).
2. Add an opt-in reverse transport: an agent flag like `--connect-hub <addr>`
   (and `DOZZLE_CONNECT_HUB`) that dials the hub and registers, plus a hub flag
   to enable the inbound listener and a token.
3. Prototype the **reverse-tunnel** variant first (agent dials hub, hub runs the
   existing `AgentService` client over the tunnel). If that proves awkward, fall
   back to the bespoke bidi protocol modeled on `cloud.proto`.
4. Reuse the cloud client's reconnect/backoff/cancel/semaphore code rather than
   reinventing it.

This gives NAT/fleet users the dial-in model without disturbing the simple,
well-tested pull model that already works for the common case.

## Key references

- Hub-side agent client (dials out today): `internal/agent/client.go`
- Agent gRPC server (listens today): `internal/agent/server.go`,
  `internal/support/cli/agent_command.go`
- Agent RPC surface: `protos/rpc.proto`
- Discovery / retry: `internal/support/docker/retriable_client_manager.go`,
  `internal/support/docker/swarm_client_manager.go`
- Shared-cert mTLS: `internal/support/cli/certs.go`
- Inverted dial-out precedent: `internal/cloud/client.go`, `protos/cloud.proto`
