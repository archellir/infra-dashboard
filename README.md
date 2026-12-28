# infra-dashboard

A web page that shows what runs on your [a4s](https://github.com/arcbjorn/a4s) servers, and why something does not.

![The first page: one problem and its reason, two servers with their load, all apps, jobs and the latest changes](docs/overview.png)

- **All servers on one page.** Each has a control plane of its own, and the page asks all of them.
- **The reason, not only the color.** What is broken comes first, with what a4s says about it.
- **What changed.** The latest commits, and which apps they were for.
- **Logs, alerts and charts beside it.** What an app printed, the requests to it, every alert with its rule, and a page for
  queries of your own. Each part is optional.
- **Live.** The page updates itself when something changes.
- **Only reads.** It holds a key that can change nothing, and it has no buttons that do.

One program of about 10 MB, without a database.

![The logs of all servers, with those of an app that has a problem](docs/logs.png)

## Try it

```sh
docker run --rm -p 8080:8080 ghcr.io/archellir/infra-dashboard --demo
```

Open <http://localhost:8080>. The servers there are invented.

## Set it up

You need a4s v0.9.0 or later on each server.

1. **Make a [reader key](https://github.com/arcbjorn/a4s/blob/master/docs/operations.md#read-only-access)** and give each
   server its public half:

   ```sh
   a4s keygen --out dashboard
   sudo install -m 644 dashboard.pub /etc/a4s-server/readers/
   sudo systemctl restart a4s-server
   ```

2. **Name the servers** in a file, see [`examples/config.json`](examples/config.json):

   | Field | Description |
   | --- | --- |
   | `title` | Heading of every page |
   | `every_seconds` | How often each server is asked. Default: 5 |
   | `servers[].name` | Name on the page. Lowercase letters, digits and dashes |
   | `servers[].address` | Where the a4s server serves its metrics (`--metrics`) |
   | `servers[].key_id` | Name of the `.pub` file on that server, without the ending |
   | `servers[].key_file` | File with the private key |
   | `metrics.url` | Optional. Prometheus, VictoriaMetrics or another server with the same query API, for charts |
   | `metrics.label` | Label that holds the name of a server, as in `servers[].name`. Default: `instance` |
   | `logs.url` | Optional. [VictoriaLogs](https://docs.victoriametrics.com/victorialogs/), for the logs |
   | `logs.server_field` | Field that holds the name of a server. Default: `node` |
   | `logs.file_field` | Field that holds the file a line is from. Default: `file` |
   | `logs.quiet` | Phrases of lines that are hidden unless somebody asks for the noise, such as `["Blackbox-Exporter"]` |
   | `alerts.url` | Optional. vmalert or Prometheus, for the alerts |
   | `address` | Optional. Where the page is, such as `https://servers.example.com`. Other names lead there |

3. **Run it:**

   ```sh
   infra-dashboard --config config.json --listen 127.0.0.1:8080
   ```

The charts of a server use the metrics of [node exporter](https://github.com/prometheus/node_exporter), and those of an
app the metrics of the a4s node agent.

The logs are found by the names of their files. Collect these on each server, for example with
[vlagent](https://docs.victoriametrics.com/victorialogs/vlagent/):

| Files | Shown as |
| --- | --- |
| `/var/log/a4s/allocations/*.log` | the log of each app |
| `/var/log/a4s/gateway/access.log` | requests |
| `/var/log/syslog` or `messages` | system |
| `/var/log/auth.log` or `secure` | logins |

To lead from a message about an alert to its page, start vmalert with
`-external.url=https://servers.example.com -external.alert.source='alerts/{{ .Labels.alertname }}'`.

## Security

**The pages have no login.** They show names, addresses, images and errors of everything that runs, and with `logs` also
what your apps print and the addresses of your visitors. Put a gateway with a login in front, such as the [`login` of an a4s route](https://github.com/arcbjorn/a4s/blob/master/docs/goal-reference.md),
or serve them in a private network only.

A page loads nothing from other sites and runs no script but its own, which a content security policy enforces.
[Report a vulnerability](https://github.com/archellir/infra-dashboard/security/advisories/new) in private.

## Development

```sh
go run . --demo       # http://localhost:8080
go test ./...
```

The pages are Go templates (`internal/web/pages`) that work without a script. [htmx](https://htmx.org) replaces what changed,
and [Apache ECharts](https://echarts.apache.org) draws the charts. Both are
[part of the program](internal/web/static/licenses/README.md), so there is no build step besides `go build`.

## License

[Apache-2.0](LICENSE)
