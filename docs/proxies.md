# Proxies

Add a listener and a dialer with the same label to the network configuration.
In this example a connection to `127.0.0.1:8080` on `front` reaches the Unix
socket on `back`.

```yaml
nodes:
  front:
    address: fd00::1
    proxies:
      - label: web
        role: listen
        network: tcp
        address: 127.0.0.1:8080
  back:
    address: fd00::2
    proxies:
      - label: web
        role: dial
        network: unix
        address: /run/web.sock
```

Each node can have one listener and one dialer per label. Labels are
case-sensitive and must contain 1 to 255 bytes. A listener can start before
a matching dialer exists.

| Network | Address | Compatible peers |
|---|---|---|
| `tcp` | Host TCP address, e.g. `127.0.0.1:8080` | `tcp`, `mesh-tcp`, `unix` |
| `unix` | Unix stream socket path | `tcp`, `mesh-tcp`, `unix` |
| `mesh-tcp` | Mesh IPv6 address, e.g. `[fd00::1]:8080` | `tcp`, `mesh-tcp`, `unix` |
| `udp` | Host UDP address, e.g. `127.0.0.1:5353` | `udp`, `mesh-udp` |
| `mesh-udp` | Mesh IPv6 address, e.g. `[fd00::1]:5353` | `udp`, `mesh-udp` |

Mesh listeners must use the node's own mesh address. Host listeners with an
empty host bind to all interfaces. Anyone who can reach the listener can use
the destination with the dialer's permissions. Unix sockets forward bytes only.
The proxy needs ordinary permission to access its endpoints.

## Selection and lifetime

New streams prefer the lowest routing cost. A dialer on the same node has
cost zero. Equal costs use a stable hash of the listener node address, label
and dialer node address. If setup fails, the listener tries the next candidate
with a five-second timeout per attempt. It closes the client connection if
none succeeds. Established streams retain their endpoints across route and
proxy configuration changes until they close or the node stops.

UDP keeps each client address and port paired with one dialer until 60 seconds
of inactivity. Removing the listener closes its local UDP mappings. Datagrams
without an available dialer are dropped. UDP provides no delivery confirmation.

`connectopus status` reports local endpoints, active flow counts, draining
endpoints and the preferred dialer for new flows. Existing flows can use a
different dialer. The same information is available under `status.proxies`
in GraphQL.

## Transport

All nodes along a route must support proxy packets. Transit nodes forward
them using the ordinary routing table. Endpoint nodes share one private
userspace stack per node, created on first use and released after the last
endpoint and flow are gone. Its TCP and UDP port 7769 is isolated from
ordinary mesh ports. Stream setup exchanges a protocol version and label
before forwarding bytes. UDP datagrams include the version, label and flow ID.
