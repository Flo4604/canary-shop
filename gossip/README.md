# gossip: a gossip cluster on Unkey private networking

A small gossip cluster that runs across all instances of one deployment, in
every region. It uses only the Go standard library and has its own module.

- Each instance resolves `UNKEY_PRIVATE_HOST` every 5 s. The answer lists
  every ready instance of the deployment, in every region. Those addresses are
  its peers.
- Every second it raises its heartbeat and sends one UDP packet, on port 7946,
  to 2 random peers. The packet carries its heartbeat, a few other members it
  knows, and the messages it knows, newest first.
- A new message is pushed at once to 2 random peers in the sender's region
  and to 1 random peer in each other region. An instance that hears a message
  for the first time forwards it at once to 2 other peers in its own region.
  So a message crosses between two regions once, not once per instance. The
  rounds then fill in what an instance missed, for example when the chosen
  peer in a region was down. A member whose heartbeat stops rising is suspect after
  5 s, dead after 15 s, and forgotten after 1 min.
- It accepts packets only from addresses in its current DNS answer.
- Each instance also says a line by itself about once a minute.

The page shows the members as the serving instance sees them, and a table of
messages against instances: which instance holds each message, how long after
it was said it arrived there, and over how many hops. To get that, the serving
instance asks every instance for `/api/node` over HTTP.

`POST /api/say` with `{"text": "..."}` says a message on the serving instance,
up to 140 characters and once per second.

`POST /api/kill?ip=<address>` kills one instance, which must be in the DNS
answer. It stops gossiping, fails `/healthz` so it leaves the DNS answer, and
exits after 20 s. The others mark it suspect after 5 s and dead after 15 s.
When Kubernetes restarts it, it keeps its ID and rejoins with a new
incarnation, so its heartbeat counts from 0 again.

## Run on Unkey

Create a Git app from this repository with root directory `gossip` and
Dockerfile `Dockerfile`. Expose port 8080 and use `/healthz` for liveness. Run
it with 2 or more instances in more than one region. Private networking must
be on for the workspace, so the instances get `UNKEY_PRIVATE_HOST`.
