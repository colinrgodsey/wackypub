# Plan: queue messages for a busy agent

Status: plan only. Implementation follows in subsequent commits on
`phineas/queue-messages-for-a-busy-agent`.

## Where the queue lives: on disk, in the agent's folder

The queue is a set of ticket files under `<agentDir>/queue/`, created
with `0700` and written `0600`, each holding the user message, A2A
metadata, the owner's PID and the creation time. The session lock is
shared by processes, so the queue must be too: a ticket created by one
`wackypub agent prompt` process is visible to every other process and to
the server. Ticket creation and sequence assignment happen under a
short `flock` on `<agentDir>/queue.lock`; sequence numbers are max+1.

Every `AddAndGenerateTurnStream` (native path) takes a ticket before
touching the session lock. Only the lowest-sequence ticket may claim
the session lock (checked with a non-blocking `LOCK_NB` probe); the
rest poll (50 ms) until they are head and the lock is free, then delete
their ticket and proceed. That gives FIFO ordering across processes
and between CLI senders and server turns, and the fast path is
unchanged: empty queue + free lock means claim immediately, no queued
response.

The session file is written only after the lock is acquired, exactly
as today: a queued message never appears in the session file before
its turn starts.

## What the sender sees

A new, additive set of fields on `AddAndGenerateTurnStreamResponse`:
`queued` (bool), `queue_id` (string), `position` (how many accepted
messages are ahead). When a turn has to wait, the server sends one
queued response immediately, with the queue id and position. The CLI
prints `Queued for agent ...: N message(s) ahead (queue id ...)`. When
the turn starts, the normal response stream follows. Idle agents answer
as today with no queued message in between. Old clients ignore the new
fields; the queued response carries empty text, so old clients must
skip empty-text chunks rather than render a blank bubble - wackyweb
needs that check in the second PR.

## Disconnect and restart behavior

Tickets are durable, so an accepted message survives its sender. If the
sender's process dies while its ticket waits, the ticket goes stale:
the owner PID is dead (checked with `kill(pid, 0)`) and the ticket is
past a 2-second grace period. Any process that finds a dead head ticket
adopts it: it deletes the ticket and runs the stored message as a real
turn (hooks, session write, generation) before its own. A dead head
ticket therefore never blocks the agent, and an accepted message runs
even if the server restarts: the next process to touch the queue
adopts the orphans, and `tcp-serve` drains dead tickets at startup.
Pid reuse within the grace window is the only false-negative window,
and it is bounded to 2 seconds.

## Bridged agents

A bridge that runs the turn itself (one process per call, e.g.
wackyacp) has no server behind it to hold a queue, so its queue lives
in the routing server that dispatches it. Before forwarding an
`AddAndGenerateTurnStream` for a bridged agent, the routing server
takes a ticket in a per-agent in-memory FIFO (the same place that
tracks in-flight bridged streams for cancel). If a bridged turn is
already in flight, the request waits behind it and the client gets the
same queued acknowledgement. When the forwarded turn completes, the
next queued request is released. Bridged queued entries live only in
the routing server process: if the sender disconnects while queued,
the entry is dropped (there is no client stream to deliver to), and a
restart drops them, logged. Native agents get disk durability;
bridged agents get cross-client FIFO ordering at the routing server.

## stdio-serve

A `stdio-serve` child holds a disk ticket like any other process. If
the child ends with its sender while a message waits, the ticket goes
stale and is adopted by the next process to touch the queue, so the
message still runs. If the child ends mid-turn, the flock is released
by the OS and the ticket is already gone (claimed tickets are deleted).

## Queued cancellation vs running-turn cancel

`CancelTurn` keeps meaning "stop the running turn". A new RPC
`CancelQueuedTurn` (agent_id + queue_id) deletes the waiting ticket
file without touching the running turn or queue order. The CLI exposes
it as `wackypub agent cancel <id> --queued <queue_id>`.

## Compatibility

New proto fields and one new RPC are purely additive. Old clients work
against a new server (queued responses are ignored; empty-text chunks
must be skipped by renderers). A new client against an old server just
waits on the session lock as today.

## Tests

- Two and three senders at once (CLI processes and server): order
  preserved, positions reported.
- Sender disconnects while queued: the message still runs.
- Sender process dies while queued: its ticket goes stale and is
  adopted by the next process; the agent is never blocked.
- Queued message taken back via CancelQueuedTurn; running turn untouched.
- Cancel of the running turn with others waiting: next queued turn runs.
- Server stops with messages queued: tickets survive on disk and are
  adopted on the next run; no silent loss.
- Bridged agent through a routing server: second prompt queues behind
  the first and gets a queued acknowledgement.
- Local CLI prompt while the server runs a turn for the same agent.
- Old client: plain request against the new server works unchanged.
