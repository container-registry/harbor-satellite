# Air-gapped peer copy

When Harbor is unreachable, Satellite B can fill missing images from Satellite A's bring-your-own registry using the last-known replication state. Both Satellites need an initial replication with Harbor available. A needs to keep serving the requested repository and digest, and B needs to retain its configuration and replication state across restarts.

## Run the demo

With Docker Compose, Task, `sh`, and `curl` available, run this from the repository root:

```sh
task e2e-peer-copy
```

The demo uses the test Harbor and Ground Control stack on ports 8080 and 9080. Run it with those ports free and the other E2E stacks stopped. It downloads and builds its containers before simulating the outage.

1. Satellite A pulls the test image from Harbor into its BYO registry. Satellite B completes a replication while Harbor is online and saves the image's desired state.
2. The task stops Harbor and Ground Control, clears B's test registry, and restarts B with its saved state. It compares the OCI manifest digest served by B's registry with the one served by A's registry.
3. The task clears B's test registry again, changes B's local group, and waits for another offline replication attempt. B's registry must return HTTP 404 for the image while the same digest remains available at A.

The task removes its containers and test volumes when it exits.

## Configure a trusted peer

Configure A to replicate into a BYO registry that B can reach. Add the following block to B's `app_config`:

```json
{
  "peer_distribution": {
    "enabled": true,
    "reachout_sats": "group",
    "local_groups": ["edge-site-a"],
    "static_peers": [
      {
        "id": "satellite-a",
        "url": "https://registry-a.example.com:5000",
        "groups": ["edge-site-a"]
      }
    ]
  }
}
```

Set `url` to the base URL of **A's BYO registry**, with the scheme and port as needed. Use HTTPS with a certificate trusted by B. If the registry requires authentication, set `username` and `password` in the peer entry. The demo uses plain HTTP on its local Docker network with `app_config.use_unsecure` enabled.

In group mode, B will consider a configured peer only when at least one of its `groups` also appears in B's `local_groups`. Check B's logs for `artifact replicated from peer` after a successful copy. If B reports that no peer completed the copy, check for a shared group, verify that B can reach the registry endpoint, and confirm that A's registry serves the repository at the digest in B's saved state.
