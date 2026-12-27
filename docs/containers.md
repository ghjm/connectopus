# Podman containers on the Connectopus mesh

Add `containers` under a node in the signed mesh configuration. Each container
gets a mesh IPv6 address, a network namespace and a DNS name. Only nodes
hosting containers need Podman. They need Linux, working rootless Podman,
`unshare`, permission to create namespaces and access to `/dev/net/tun`.

## Try it

This example runs a web server and a client on one node. Choose unused
addresses in your mesh. For an existing deployment, add just the containers
to the appropriate node and keep its other settings.

```yaml
global:
  domain: connectopus.test
  subnet: fd00::/8
nodes:
  foo:
    address: fd00::1:1
    containers:
      web:
        address: fd00::1:2
        image: docker.io/library/node:24-bookworm-slim
        command:
          - node
          - -e
          - |
            const http = require("node:http")
            http.createServer((req, res) => res.end("Hello mesh\n")).listen(8080, "::")
      client:
        address: fd00::1:3
        image: docker.io/library/alpine:latest
        command: [sleep, "86400"]
```

Use the account that runs the node to check the deployment.

```sh
connectopus container status --node foo
podman exec connectopus-client.foo cat /etc/resolv.conf
podman exec connectopus-client.foo wget -O - http://web.foo.connectopus.test:8080/
```

The client should print `Hello mesh`. For a two-node demo, move the client
to another connected node, keep its unique address and change the Podman
container name to match. The server URL stays the same.

## Network

The name is `<container>.<node>.<domain>`. The read-only resolver file points
to the node's mesh address and searches `<node>.<domain>` followed by
`<domain>`. Keep the node DNS server enabled. Applications using the system
resolver can use a sibling's short name or a fully qualified mesh name.

Applications must listen on IPv6. Every listener bound to the mesh address
or IPv6 wildcard is accessible from the mesh. Use application authentication.
Loopback is private to the container. There is no port publishing or default
Internet gateway. Podman pulls images using the host's networking.

`connectopus nsenter --node foo --netns web` opens a host shell in the
workload's network environment. Use `podman exec` for the container filesystem.

`host_interfaces` replaces `tun_devs` for optional host access. It retains the
same mapping of interface names to device, address and cost. Remove old
`namespaces` entries. Containers manage their own namespaces. Existing
node-level services remain available.

## Container options

```yaml
database:
  address: fd00::1:4
  image: docker.io/library/postgres:17
  restart: on-failure
  environment:
    POSTGRES_DB: webmail
    POSTGRES_PASSWORD:
      type: podman-secret
      name: webmail-password
  volumes:
    - name: data
      path: /var/lib/postgresql/data
  cpus: 1.5
  memory: 1g
```

- Use a lowercase DNS label for the container key. Assign a unique IPv6
  address. Use a fully qualified image reference, optionally pinned by digest.
- `command` and `entrypoint` are argument lists. Include a shell explicitly
  if the command requires shell syntax.
- Plain environment values travel with the signed configuration. Create
  Podman secrets under the node account before deploying. Podman supplies
  the secret as an environment variable. Recreate the container after
  rotating it. Application logs can expose secrets.
- Named volumes are directories under
  `<node-data-dir>/containers/<container>/<volume>`. Podman mounts them
  privately with `:Z`. On first creation, directories default to mode
  `0777` beneath private parents. Specify numeric `uid` and/or `gid` on the
  volume to use mode `0700` and container IDs mapped by Podman. An omitted
  ID defaults to zero. Existing directories retain their permissions and
  contents. Renaming a container or volume selects a different directory.
- `memory` and `cpus` pass through to Podman when set.
- `restart` defaults to `always`. Use `on-failure` to retry errors and
  nonzero exits, or `never` to wait for a manual restart or config change.
  A new node startup attempts all configured containers. There is no
  dependency ordering.

## Operations

```sh
connectopus container status --node foo
connectopus container logs web --node foo
connectopus container restart web --node foo
connectopus container pull web --node foo
connectopus container status --node foo --proxy-to bar
```

Use `--node` to choose the local control socket and `--proxy-to` to target
another node. Logs include up to 200 lines. Pull and restart requests are
asynchronous. Check status for the outcome. Pull refreshes the configured
image and recreates the workload if its image ID changes. Restart recreates
it using the local image if available.

Changing a container's configuration stops it before starting its
replacement. Startup pulls missing images. Removing a container or stopping
the node removes its writable layer. Store persistent data in named volumes,
which survive both operations and `init --force`. Back up volumes separately.

## Integration test

On Linux, the opt-in test starts an isolated node with the two images above.
Podman pulls them if missing. The client resolves the short name `web`,
makes an HTTP request and saves the result in a named volume. The test
restarts the client through GraphQL and checks that the second run sees
both results. It uses a temporary signing key and node data directory.

```sh
make connectopus
CONNECTOPUS_TEST_BINARY="$PWD/connectopus" go test -count=1 -run '^TestPodmanMesh$' ./pkg/connectopus
```
