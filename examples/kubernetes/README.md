# Running shmem on Kubernetes

A reference container image and Helm chart for self-hosting the shmem team
memory server (`shmem-mcp`) on Kubernetes.

**This is an example, not a product.** It is not published to a chart
repository, it carries no compatibility guarantee across shmem releases, and
it is not covered by support. Copy it, read it, change what your cluster
needs. The value here is less the YAML than the four constraints encoded in
it, which are not discoverable from the binary.

## What you are deploying

One pod. The server keeps facts in SQLite on a single volume, with writers
serialized by an `flock()` on the data directory. There is no leader
election and no shared-storage coordination, so the deployment is
single-writer by construction:

- **It does not scale horizontally.** The chart has no `replicaCount` and
  hard-codes one replica. Give the pod more CPU and memory instead.
- **It is a StatefulSet, not a Deployment.** A StatefulSet update terminates
  the old pod and waits for it to be deleted before creating the new one. A
  Deployment's default rolling update overlaps them, which with one volume
  is at best a stuck rollout and at worst two writers.
- **The volume must be block storage, ReadWriteOnce.** EBS, PD, Ceph RBD,
  vSphere. Not NFS, not EFS, not SMB, not anything else where `flock()` is
  advisory — the failure mode there is corruption, not an error message.
- **`--host 0.0.0.0` is mandatory.** `shmem-mcp` binds `127.0.0.1` by
  default; in a pod that means nothing, including the kubelet, can reach it,
  so readiness never passes and the Service never gets an endpoint. The
  chart sets it. If you write your own manifests, this is the first thing
  that will go wrong.

Agents connect over HTTP and keep their own local store in sync, so a user's
`shmem ask` is served locally and does not depend on this server being
reachable. The server is the sync and sharing point, not the read path.

## Build the image

No public image is published, so build one. The Dockerfile pulls a released
tarball rather than building from source, so it needs no source checkout:

```bash
docker buildx build \
  --platform linux/amd64,linux/arm64 \
  --build-arg SHMEM_VERSION=0.3.18 \
  -t registry.example.com/shmem-mcp:0.3.18 \
  --push examples/kubernetes
```

The result is a `scratch` image — static binaries and a CA bundle, with no
shell, package manager, or base distribution in it. Both binaries are built
`CGO_ENABLED=0` against a pure-Go SQLite driver, so there is no libc and
nothing in the image to patch. The build verifies the tarball against the
published `checksums.txt` and fails closed.

It comes out around 115 MB, essentially all of it the two Go binaries
(~45 MB each). `--build-arg INCLUDE_CLI=false` drops the `shmem` CLI and
brings it to about 56 MB; keep the CLI if you want `shmem admin status`
available inside the pod, since there is no shell to fall back on.

For a single architecture, plain `docker build` works; `TARGETARCH` defaults
correctly.

## Authentication

The server authenticates bearer tokens against a `keys.json` file that maps
each token to an identity:

```json
{
  "keys": {
    "a-long-random-token-per-user": {
      "user": "alice@example.com",
      "agent": "claude-code",
      "root": "/data/users/alice"
    },
    "another-long-random-token": {
      "user": "bob@example.com",
      "root": "/data/users/bob"
    }
  }
}
```

`user` is the account identity: it is what every authorization decision,
including every share, is checked against, and what `owner_user` records.
`root` gives that user their own data root — omit it and everyone shares one
store, which is almost never what you want. `agent` is optional.

That is the original, plaintext format, which still works. Prefer a file
that stores only hashes of the tokens, so the Secret itself doesn't hand out
working tokens. The mounted file is read-only, so build it outside the
cluster with `shmem-mcp keys`, pointing `--root` at a local directory
(each `create` prints its token once, to hand to its user):

```bash
mkdir -p keys && chmod 700 keys
shmem-mcp keys create alice@example.com --root ./keys --agent claude-code --data-root /data/users/alice
shmem-mcp keys create bob@example.com --root ./keys --data-root /data/users/bob
```

`shmem-mcp keys migrate --root ./keys` converts an existing plaintext
`keys.json` there instead (delete the `.bak` it leaves once you're done).
Then create the Secret out of band so nothing secret enters your values file:

```bash
kubectl -n shmem create secret generic shmem-keys --from-file=keys.json=keys/keys.json
```

then set `auth.existingSecret=shmem-keys`.

To rotate or revoke, run `shmem-mcp keys rotate|revoke <id> --root ./keys`
on the same local directory and replace the Secret's contents.

**Rotating a token needs a pod restart.** `keys.json` has to live inside the
server root — that directory also holds `groups.json`, `auth.db` and the
per-user data roots, so it is the persistent volume, and there is no
separate config path to point elsewhere. The chart therefore mounts the
Secret as a single file with `subPath`, and the kubelet never refreshes a
`subPath` mount. After editing the Secret:

```bash
kubectl -n shmem rollout restart statefulset/shmem
```

(If you set `auth.keys` instead, `helm upgrade` rolls the pod for you — the
chart checksums the rendered Secret into a pod annotation.)

The chart refuses to render if no authentication is configured at all —
neither a keys Secret nor `env.SHMEM_OAUTH_ISSUER`. An HTTP transport with
neither accepts every request unauthenticated, which is not a default worth
offering.

It likewise refuses to render if you set `env.SHMEM_ROOT` or `env.HOME`.
Those would be emitted after the chart's own values and Kubernetes keeps the
last duplicate, which would move the server root away from the volume where
`keys.json` is mounted — leaving a server that starts cleanly and
authenticates nobody. Use `persistence.mountPath` to relocate the data root;
it moves the volume and the keys file together.

### Using your identity provider instead

Static tokens mean distributing and rotating a secret per user. If you run
OIDC, the server can authenticate sign-ins against it directly — set

```yaml
env:
  SHMEM_OAUTH_ISSUER: https://idp.example.com
  SHMEM_SERVER_DOMAIN: shmem.internal.example.com
```

and users run `shmem login` instead of pasting a token. `keys.json` is then
only needed for service accounts, and the chart installs without one — the
authentication guard accepts either. This is usually the better fit where
SSO is already mandatory.

Migrating existing `keys.json` accounts to sign-in identities uses
`shmem-mcp accounts bind`, which has to run inside the pod. That subcommand
refuses to run unless the process uid owns the server root, and `fsGroup`
leaves the volume root owned by uid 0 on most CSI drivers — so it fails
unless you also set `initChown.enabled=true`, which chowns the volume once
at startup. It is off by default because it adds an init container with a
shell, which the main image deliberately does not have. The server itself
does not need it.

Deleting an account (`shmem-mcp accounts delete`) also runs inside the pod
and needs the same ownership. For an account with `keys.json` keys, revoke
them in the Secret first (`shmem-mcp keys revoke <id> --root ./keys`, then
update the Secret and restart the pod, as above): the mounted file can't be
rewritten in place, so the command refuses to start while the account still
has keys in it.

## Install

```bash
helm install shmem ./examples/kubernetes/chart \
  --namespace shmem --create-namespace \
  --set image.repository=registry.example.com/shmem-mcp \
  --set auth.existingSecret=shmem-keys \
  --set persistence.storageClassName=gp3 \
  --set ingress.enabled=true \
  --set ingress.host=shmem.internal.example.com
```

Provider API keys go in their own Secret, referenced by `envFromSecrets`,
so they land as environment variables and not in the release values:

```bash
kubectl -n shmem create secret generic shmem-provider-keys \
  --from-literal=ANTHROPIC_API_KEY=...
helm upgrade shmem ... --set envFromSecrets[0]=shmem-provider-keys
```

## Connecting agents

Per user, on their own machine:

```bash
shmem remote add origin https://shmem.internal.example.com/mcp --token <their-token>
shmem whoami
```

Terminate TLS at the ingress — the token travels in the `Authorization`
header, and the client will not send it in cleartext to a non-loopback host.

This works whether or not the user registers an MCP server with their agent.
The CLI speaks MCP over HTTP on the wire, so a CLI-and-skills setup needs no
MCP client registration at all.

## Operating it

**Health.** `GET /health` is unauthenticated, for probes and load
balancers. It reports the running version, so treat that as public.

**Upgrades.** Build the new image tag, then
`helm upgrade ... --set image.tag=X.Y.Z`. The StatefulSet replaces the pod
in place; expect a short outage, because there is one pod by design. Agents
queue writes locally while the server is down and drain them on the next
sync, so a brief restart is not lossy.

**Backups.** Snapshot the PVC, or run a `CronJob` that copies the data
directory out. Prefer a volume snapshot taken by your CSI driver to a naive
`cp` of a live SQLite database — a mid-write copy is not a valid database.

**Inspecting the store.** The image has no shell, but the `shmem` CLI is in
it and `exec` does not need one:

```bash
kubectl -n shmem exec statefulset/shmem -- /usr/local/bin/shmem admin status
```

**A pod that will not reschedule.** If the node running the pod goes
unreachable, Kubernetes deliberately will not start a replacement until the
node object is deleted or the pod is force-deleted. That is the at-most-one
writer guarantee, not a stuck rollout. Force-deleting the pod while the old
node may still be running it is exactly the thing the guarantee prevents.

## Files

| File | Purpose |
| --- | --- |
| `Dockerfile` | Multi-arch `scratch` image built from a release tarball |
| `chart/` | Helm chart: StatefulSet, Service, optional Ingress, Secret |
