# Container MVP implementation decisions

- Run one supervisor per reconciler child. Startup, image downloads and retries
  run asynchronously. Retry delays double from one second to one minute and
  reset after a minute of uptime. The default policy is `always`.
- Use the local Podman CLI. The runtime name is `connectopus-<container>.<node>`.
  The labels `connectopus.node` and `connectopus.container` identify ownership.
  Cleanup targets the ID returned by creation. A name collision fails startup
  without replacing the existing container.
- Launch the shim through `podman unshare unshare --net --mount --uts`.
  The first command joins Podman's user namespace. The second creates private
  namespaces. Pass the packet socket on stdin and read the shim PID from
  its readiness message. Podman joins that PID's network namespace. The shim
  relays packets between the TUN and the existing mesh router.
- Mount a generated per-container resolver file read-only with a private
  SELinux label. The shim's mount namespace is separate from the container's.
  Resolver injection is unconditional for the MVP.
- Initialize volume permissions once. The default is writable by all users
  within the container. Explicit UID/GID settings select owner-only access.
  Never recursively change ownership. Restrict host paths to named directories
  beneath the node data directory. Preserve those directories on reinitialization
  by making `init --force` overwrite only the configuration and signature.
- Give Podman three seconds to stop the container before forced removal.
  Bound the cleanup command to eight seconds. Do not pull during cleanup.
- Keep the control API responsive by queuing manual pulls and restarts.
  GraphQL queries are `containers` and `containerLogs`. Mutations are
  `pullContainer` and `restartContainer`. Retain the last 200 log lines of
  an exited process in memory until the workload is removed or replaced.
- Configuration validation covers container names, required fields, restart
  policies, environment sources and volume paths. Operators still allocate
  distinct mesh addresses and avoid DNS collisions.
- The node command handles SIGINT and SIGTERM until container cleanup finishes.
  Podman commands run in separate process groups so repeated Ctrl+C cannot
  interrupt removal. The mesh packet sockets are
  close-on-exec so runtime subprocesses do not inherit them.
