# Plan: queue messages for a busy agent

Status: plan only. Implementation follows in subsequent commits on this branch.

## Acceptance and FIFO ordering

The queue lives in the server (`AgentSDK`), per agent, in
`addAndGenerateTurnStreamImplWorkspace` - the point where every native turn
takes the session lock. Each incoming turn first takes a ticket in the
per-agent FIFO queue. Only the head ticket may attempt the session lock.
If the queue is empty and the lock is free, the turn proceeds exactly as
today (idle fast path, no queue involvement). If the agent is busy, the
turn waits on its own release channel behind the queue; the head ticket's
completion releases the next ticket, so messages are handled strictly in
the order they were accepted. The session file is written only after the
lock is acquired, exactly as today - a queued message never appears in
the session file before its turn starts.

## What the sender sees

A new, additive set of fields on `AddAndGenerateTurnStreamResponse`:
`queued` (bool), `queue_id` (string), `position` (how many accepted
messages are ahead). When a turn has to wait, the server sends one queued
response immediately - before the lock is taken - with the queue id and
position. When the turn starts, the normal response stream follows. An
idle agent answers as today with no queued message in between. Old
clients ignore the new fields and see an empty-text chunk, then the turn
as before.

## Disconnect and restart behavior

A queued entry lives in the server process, not in the sender's
connection. If the sender disconnects while queued, the entry stays in
the queue and runs when its turn comes (on a detached context, results
discarded), like a running turn does today. The queue is in-memory only:
if the server stops, queued-but-unstarted messages are dropped, not
retried. The shutdown path logs each dropped entry by agent and queue id,
and open streams get a stream error - the loss is never silent, but a
restart does not resurrect queued messages.

## Queued cancellation vs running-turn cancel

`CancelTurn` keeps meaning "stop the running turn". A new RPC
`CancelQueuedTurn` (agent_id + queue_id) removes a waiting entry without
touching the running turn or the queue order behind it. The CLI exposes
it as `wackypub agent cancel <id> --queued <queue_id>`.

## Compatibility

New proto fields and one new RPC are purely additive. Old clients work
against a new server (queued responses are ignored). A new client against
an old server just waits on the session lock as today. Bridged agents
queue at the same SDK impl point once the turn reaches the real server;
local CLI dispatch to a bridged agent still holds the lock in the sender
process, as today.

## Tests

- Two and three senders at once: order preserved, positions reported.
- Sender disconnects while queued: the message still runs.
- Queued message taken back via CancelQueuedTurn; running turn untouched.
- Cancel of the running turn with others waiting: next queued turn runs.
- Server stops with messages queued: entries dropped and logged, streams
  error, no silent loss.
- Bridged agent: queue applies at the server impl.
- Local CLI prompt while the server runs a turn for the same agent.
- Old client: plain request against the new server works unchanged.
