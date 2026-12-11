# Traefik on Quasidock

The [Traefik 3.8 recipe](../recipes/traefik/3.8.json) builds the native Windows x64
executable from the pinned v3.8.0 release sources. The `3.8`, `3`, and `latest` tags
currently select this stream. The image declares `http`
and `https` services on ports 8080 and 8443 and binds Traefik's `web` and
`websecure` entry points to the loopback ports assigned by Quasidock. The
discovery setup runs Traefik in the default `low` sandbox.

## Run a discovered route

Build the image locally, or pull `traefik` once the registry tag is available.
Run discovery in its own PowerShell terminal and leave it running. It prints
the endpoint URL. Both terminals must use the same Quasidock store.

```powershell
quasidock build recipes/traefik/3.8.json
quasidock traefik serve
```

In a second terminal, start the proxy and a backend. This example uses a
second Traefik container as the backend and enables its `/ping` endpoint.

```powershell
quasidock run -d --name ingress -p 8080:http -p 8443:https `
  -e TRAEFIK_PROVIDERS_HTTP_ENDPOINT=http://127.0.0.1:18080/dynamic traefik

quasidock run -d --name demo -p http -p https `
  -e TRAEFIK_PING=true -e TRAEFIK_PING_ENTRYPOINT=web `
  --label traefik.enable=true `
  --label 'traefik.http.routers.demo.rule=Host(`demo.test`) && Path(`/ping`)' `
  --label traefik.http.services.demo.loadbalancer.server.port=8080 traefik

curl.exe --noproxy '*' -H 'Host: demo.test' http://127.0.0.1:8080/ping
```

The request returns `OK` after Traefik's next poll, normally within five
seconds. Stopping or pausing `demo` removes its route on the next poll.
Starting or unpausing it restores the route using its current published port.
`quasidock traefik serve --port PORT` changes the discovery port. A port of `0`
selects a free port. Ctrl+C stops discovery. Traefik keeps the last routing
configuration during a discovery outage and resumes polling when it recovers.

## Supported labels

| Label | Behavior |
| --- | --- |
| `traefik.enable=true` | Opts the container into discovery. |
| `traefik.http.routers.<router>.rule` | Required Traefik v3 rule, such as `Host` or `PathPrefix`. |
| `traefik.http.routers.<router>.service` | Selects a service whose port is labeled below. |
| `traefik.http.services.<service>.loadbalancer.server.port` | Selects the numeric container TCP port. Quasidock resolves its current host port. |
| `traefik.http.routers.<router>.tls=true` | Serves the route on `websecure` with TLS. Otherwise it uses `web`. |

Use letters, digits, hyphens, or underscores in router and service names.
Without a service selector, discovery uses the service matching the router's
name or the sole labeled service. With no service labels, it can infer a
target when exactly one eligible TCP port is published. Each router points
to one HTTP upstream on IPv4 loopback. Publish the backend with `-p SERVICE`
or an explicit `127.0.0.1` or `0.0.0.0` binding. Discovery skips routes with missing
or ambiguous ports and conflicting identical rules on the same entry point.
It reports those issues on stderr. Traefik logs errors parsing rule expressions.

## Load a TLS certificate

Place `server.crt` and `server.key` in `C:\quasidock-traefik-tls`. The directory
and Quasidock store must be on local NTFS volumes. The certificate must cover
`demo.test` for this example. In the same directory, create `traefik.yml` with
the File provider's dynamic TLS configuration.

```yaml
tls:
  certificates:
    - certFile: C:/quasidock-traefik-tls/server.crt
      keyFile: C:/quasidock-traefik-tls/server.key
```

Recreate `ingress` with the mounted directory and File provider enabled.
Recreate the backend with a TLS router for the same service.

```powershell
quasidock rm -f ingress demo
quasidock run -d --name ingress -p 8080:http -p 8443:https `
  --mount 'type=bind,source=C:\quasidock-traefik-tls,target=${data}/tls' `
  -e TRAEFIK_PROVIDERS_HTTP_ENDPOINT=http://127.0.0.1:18080/dynamic `
  -e TRAEFIK_PROVIDERS_FILE_FILENAME=C:/quasidock-traefik-tls/traefik.yml traefik

quasidock run -d --name demo -p http -p https `
  -e TRAEFIK_PING=true -e TRAEFIK_PING_ENTRYPOINT=web `
  --label traefik.enable=true `
  --label 'traefik.http.routers.demo.rule=Host(`demo.test`) && Path(`/ping`)' `
  --label 'traefik.http.routers.demo-tls.rule=Host(`demo.test`) && Path(`/ping`)' `
  --label traefik.http.routers.demo-tls.tls=true `
  --label traefik.http.services.demo.loadbalancer.server.port=8080 traefik

curl.exe --noproxy '*' --resolve 'demo.test:8443:127.0.0.1' https://demo.test:8443/ping
```

For a development certificate, pass `--cacert` with the issuing CA PEM file.
Upstream documentation covers additional provider and certificate options.
[Traefik HTTP provider](https://doc.traefik.io/traefik/providers/http/)
[Traefik TLS certificate configuration](https://doc.traefik.io/traefik/reference/routing-configuration/http/tls/tls-certificates/)

## Native Docker provider via named pipe

Traefik can also discover Quasidock containers directly through its built-in
Docker provider by running `quasidock serve` (see [Docker Named Pipe & Engine API](docker-api.md)).
Enable `useBindPortIP=true` so Traefik routes to each container's published
loopback host port.

```powershell
# Terminal 1
quasidock serve

# Terminal 2 (default --sandbox=low, or add --sandbox=appcontainer --share=network -v \\.\pipe\docker_engine:\\.\pipe\docker_engine)
quasidock run -d --name ingress -p 8080:http -p 8443:https `
  -e TRAEFIK_PROVIDERS_DOCKER=true `
  -e TRAEFIK_PROVIDERS_DOCKER_ENDPOINT=npipe:////./pipe/docker_engine `
  -e TRAEFIK_PROVIDERS_DOCKER_EXPOSEDBYDEFAULT=false `
  -e TRAEFIK_PROVIDERS_DOCKER_USEBINDPORTIP=true traefik

quasidock run -d --name demo -p http -p https `
  -e TRAEFIK_PING=true -e TRAEFIK_PING_ENTRYPOINT=web `
  --label traefik.enable=true `
  --label 'traefik.http.routers.demo.rule=Host(`demo.test`) && Path(`/ping`)' `
  --label traefik.http.services.demo.loadbalancer.server.port=8080 traefik

curl.exe --noproxy '*' -H 'Host: demo.test' http://127.0.0.1:8080/ping
```

Because `quasidock serve` streams container lifecycle events on `/events`,
starting, stopping, or pausing `demo` updates Traefik's routing table immediately.
