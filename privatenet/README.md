# netdemo: private networking demo

A small page that shows Unkey private networking from inside a deployment.
It uses only the Go standard library and has its own module, so it does not
change the shop build.

Every ten seconds the page:

- shows the instance, region, deployment, and pod IP that served it;
- lists `UNKEY_PRIVATE_HOST` and every connection variable (`<NAME>_HOST`);
- resolves each hostname and shows all the addresses it returns;
- calls one random address and shows the status, latency, and body;
- calls every other instance of this deployment directly, by the addresses
  `UNKEY_PRIVATE_HOST` returns, and shows which answered and from which region.

`UNKEY_PRIVATE_HOST` reaches this app's own replicas in every region, so its
calls go to `/whoami` and show which replica and region answered. "Call 20
times" does 20 fresh lookups and connections and counts the responders.

A target that answers with JSON that has `instance` and `region`, such as the
shop's `/version`, is labeled with the replica and region that answered.

Click an address to call that address only. The server resolves the
hostname again and accepts only an address from its current answer, with
400 for any other address.

For a connection named `foo`, set `FOO_PATH` to choose the path the page
calls, such as `/version`. The default is `/`.

## Run on Unkey

Create a Git app from this repository with root directory `privatenet` and
Dockerfile `Dockerfile`. Expose port 8080 and use `/healthz` for liveness.
Run it in more than one region to see cross-region answers on
`UNKEY_PRIVATE_HOST`. Connect it to another app of the project, such as
`shop`, to get `SHOP_HOST`.
