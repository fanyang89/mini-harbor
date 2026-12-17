## Optional site-local blob delivery

Build `go build ./cmd/edge` on Linux and `go build ./cmd/dispatcher` at
the registry. Clients keep using the central registry name. The dispatcher
redirects eligible anonymous blob GETs to a reachable site using a signed
HTTPS URL valid for five minutes. Each site needs a separate 32-byte hex
key shared only with the dispatcher.

### Edge

```sh
edge -origin https://registry.example.com -cache /var/cache/mini-harbor \
  -signed-host edge.example.com -key-file /run/secrets/site.key \
  -tls-cert /run/secrets/fullchain.pem -tls-key /run/secrets/privkey.pem
```

The signed endpoint listens on port 443 with TLS. Without the certificate
and private key, terminate TLS at a proxy forwarding to `127.0.0.1:5444`.
Preserve Host and Range. Keep the unsigned mirror on `127.0.0.1:5443`
local. Omit query strings and signed Location headers from logs.

Only complete SHA-256 verified blobs enter the cache. Hits require an
authorized origin HEAD for the requested repository, digest and size.
`X-Edge-Cache` reports `MISS`, `HIT` or `BYPASS`. Concurrent requests for
one digest share a fill. Downloads are unlimited unless `-bytes-per-second`
sets a positive aggregate payload budget. Configure external cleanup for
old files; new fills require an estimated 1% free space after the write.

### Dispatcher

Run `dispatcher -origin http://registry:5000 -config routes.json` behind
the ingress. Use the internal gateway, never the dispatcher's own route.
Example `routes.json`:

```json
{
  "TrustedProxies": ["192.0.2.1/32"],
  "Sites": [
    {"Network":"198.51.100.0/24","Host":"edge.example.com","KeyFile":"/run/secrets/site.key"}
  ]
}
```

Trust only proxies that sanitize X-Forwarded-For. The first matching
network wins. Verify that all clients in that network resolve and reach
the site before enabling redirects. Route anonymous blob GETs to port
5080. Keep writes, authentication, manifests and `?edge_origin=1` on the
original gateway. Do not cache redirects. Failed site or origin HEAD
checks fall back to the gateway before redirecting. To roll back, remove
the dispatcher route and let issued URLs expire before stopping edges.

### Statistics

Route `GET /api/edges` to the dispatcher behind your dashboard access
controls. It returns site names and aggregate statistics, cached for ten
seconds. An unresponsive site returns `stats: null`. Build the web app
with `VITE_EDGE_STATS=true npm run build` to show the `/edges` navigation
link. The dashboard refreshes every 30 seconds. Counters reset on process
restart. Saved bytes count data served from cache, including partial
downloads. Disk usage covers the entire cache filesystem.
