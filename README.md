# holocron

Web search and page fetch for AI agents (coding agents among them): one
static Go binary with a small HTTP JSON contract, meant for a trusted LAN
or tailnet. It was made for [nuclis](https://github.com/tildaslashalef/nuclis),
and any client that speaks the contract can use it.

It searches in one of two modes, chosen on its dashboard:

- **API search**, by [Parallel](https://platform.parallel.ai) or the
  [Brave Search API](https://api-dashboard.search.brave.com), with your key;
- **Local search**, by a [SearXNG](https://docs.searxng.org) that holocron
  installs beside itself, with no key and no bill.

The provider you choose answers alone. When it fails, the request fails with a
code that says why: no other provider is asked or billed behind your back. The
contract is the same whichever it is:

| Endpoint | Does |
| --- | --- |
| `GET /v1/search?q=…&n=…&freshness=…` | ranked results, each with a snippet, and from an API up to five passages |
| `GET /v1/context?q=…&tokens=…&urls=…&freshness=…` | passages from several pages that answer a query, in one call, within a token budget; API search only |
| `GET /v1/fetch?url=…&q=…&start=…&max_chars=…` | one public page as clean Markdown, paged by character offset; with Parallel also PDFs, and with `q` only the parts that answer it |
| `GET /v1/health` | the version, the mode, each provider's state, the routes, what was billed |
| `GET /v1/metrics` | Prometheus text; no queries or URLs in it |
| `GET /` | the dashboard: traffic, latency, cost, cache, recent requests, a form to try the API, and the settings |

An address guard keeps every fetch off private, loopback and link-local
addresses: at every redirect for holocron's own fetcher, and before a URL is
handed to Parallel.

Answers are cached in memory for minutes, so a repeated query or the next
page of a document costs no upstream call; `Cache-Control: no-cache`
refreshes ([SPEC.md § 8.1](SPEC.md#81-cache)).

The design, the contract and what `install` does are in
[SPEC.md](SPEC.md), the single source of truth.

## Providers

| Mode | Provider | Search | Context | Fetch | Price |
| --- | --- | --- | --- | --- | --- |
| API | Parallel | yes | yes | yes, PDFs too | search US$1 per 1,000 (fast, the default) or US$5 (advanced, used for context); pages US$1 per 1,000 |
| API | Brave | yes | yes | holocron's own fetcher | US$5 per 1,000 requests, with US$5 of free credit a month |
| Local | SearXNG | yes | no | holocron's own fetcher | free |

holocron's own fetcher reads HTML and plain text, without running JavaScript.
SearXNG asks public search engines from your own address, and they may answer
with a CAPTCHA or a refusal: expect fewer results than from an API, and
`engines_failed` in the answer to name the ones that did not take part
([SPEC.md § 9.1](SPEC.md#91-searxng-under-podman) says which engines, and why).

SearXNG asks Wikipedia only when it has a contact to give it, a web page or a
`mailto:` address sent with each of those searches. To set one, add a drop-in,
which `holocron install` leaves alone, then run `sudo systemctl daemon-reload`
and `sudo systemctl restart searxng`:

```ini
# /etc/containers/systemd/searxng.container.d/contact.conf
[Container]
Environment=SEARXNG_CONTACT_URL=https://example.com/contact
```

Until you choose, holocron uses the first of Parallel and Brave that has a key,
and SearXNG when neither has one.

## Using it from an agent's tools

- **Search, then fetch.** `/v1/search` with a small `n` (5 is plenty)
  finds pages; `/v1/fetch` reads the one worth reading. Each result's
  `snippets` are often enough to answer without a fetch.
- **Ask a fetch a question.** `q` on `/v1/fetch` returns only the parts
  of the page that answer it (`"focused": true`), a few thousand
  characters instead of a whole manual. Without `q`, page with `start`
  and `max_chars` while `truncated` is true; the next pages come from the
  cache.
- **Use `/v1/context` for a research question** that wants several
  sources at once, instead of a search and several fetches.
- **Read the error code, not the message.** `blocked_address`,
  `bad_request` and `unsupported_content` will not change on a retry;
  `busy`, `upstream_timeout` and `provider_unavailable` may.
- **Expect nulls.** `status` and `content_type` on a fetch are null when
  a remote extractor does not say.

## Commands

| Command | Does |
| --- | --- |
| `holocron serve` | the HTTP server, with the dashboard at `/` |
| `holocron search QUERY` / `holocron context QUERY` / `holocron fetch URL [--q QUESTION]` | one request without the server, JSON on stdout |
| `holocron key set\|rm PROVIDER` | store a provider's key, encrypted with systemd-creds, or remove it |
| `holocron install` | on a systemd host: holocron's user, unit and keys, and SearXNG under Podman |
| `holocron check [BASE_URL]` | the acceptance suite against a running server |
| `holocron version` | the version and toolchain |

`--mode` and `--provider` choose who answers from the command line, for example
`holocron search --provider brave QUERY`; `holocron help` lists every flag.

## Deploying

The recommended setup is holocron on a **small VM of its own**:

```text
agent (LAN or tailnet)
  └─ https://search.example.com      your reverse proxy, TLS, LAN-only name
       └─ <vm>:8080   holocron.service   /v1/search /v1/context /v1/fetch /v1/health /
            ├─ api.parallel.ai or api.search.brave.com, in API mode
            ├─ 127.0.0.1:8888   searxng.service, in local mode
            └─ its own fetcher → the public internet only
```

Why a VM and not the workstation the agent runs on:

- **The fetcher is an SSRF risk.** The model chooses the URL, and a page
  it has just read can tell it which one. On a flat home network an
  unfenced fetcher could reach the hypervisor's UI, the router and every
  unauthenticated service, and hand what it read back to the model.
  holocron's address guard refuses non-public addresses; the VM's
  firewall is the fence behind it.
- **Egress in one place**, from a guest whose firewall you control, not
  from the machine holding the agent's workspace and credentials.
- **Hostile HTML is parsed on a disposable guest**, and the provider keys
  live there, not in the agent's environment.

### 1. The VM

2 vCPU, 2 GiB of memory and 20 GiB of disk run both modes; API mode alone is
fine with 1 GiB. Any systemd Linux distribution will do; systemd 250 or later
encrypts the keys (`systemd-creds`). holocron is one static binary with no
runtime dependencies. Local mode needs Podman 4.4 or later, from the
distribution:

```bash
sudo apt install podman
```

### 2. The firewall, before anything listens

Enforce it **outside the guest**, on the hypervisor's per-VM firewall
(Proxmox VE, libvirt's nwfilter, a cloud security group), so a
compromised guest cannot turn it off. Default policy `DROP` both ways,
then:

| Direction | Allow | For |
| --- | --- | --- |
| in | TCP 8080 from the reverse proxy (or your clients) | holocron |
| in | TCP 22 from your admin machine | SSH |
| out | UDP/TCP 53 to your DNS resolver | lookups |
| out | **drop** `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, `169.254.0.0/16`, `fc00::/7`, `fe80::/10` | nothing else on the private network |
| out | TCP 80, 443 | providers, search engines, fetches, packages |
| out | UDP 123 | NTP |

The order matters: the private ranges are dropped before 80/443 is
allowed. From the guest, a `curl` to another machine on your network
should now time out, and `curl https://example.com` should answer.

### 3. The binary

Download a release on your workstation, check it, and copy it over. The
files are on this repository's releases page (`<repository>` is its
address):

```bash
curl -fL --remote-name-all <repository>/releases/download/vX.Y.Z/{holocron-linux-amd64,SHA256SUMS}
```

```bash
shasum -a 256 -c --ignore-missing SHA256SUMS
```

```bash
scp holocron-linux-amd64 SHA256SUMS <user>@<vm>:
```

Then on the VM:

```bash
sha256sum -c --ignore-missing SHA256SUMS && sudo install -m 0755 -o root -g root holocron-linux-amd64 /usr/local/bin/holocron
```

Use `holocron-linux-arm64` on an arm64 guest.

### 4. The keys, for API mode

Each key is typed at a hidden prompt on the VM, never on a command line
or in the environment:

```bash
sudo holocron key set parallel
```

```bash
sudo holocron key set brave
```

`key set` encrypts the key with `systemd-creds` into
`/etc/credstore.encrypted/holocron.<provider>-key`, readable by root only,
and systemd decrypts it for the service alone (`LoadCredentialEncrypted=`).
On a host without `systemd-creds` it writes `/etc/holocron/<provider>.key`
with mode 0600 instead. Either way it then runs `install`. `holocron key rm
PROVIDER` removes it ([SPEC.md §
9.4](SPEC.md#94-keys-holocron-key-setrm-provider)).

### 5. Install

```bash
sudo holocron install --dry-run
```

```bash
sudo holocron install
```

It creates the `holocron` system user, finds the keys, installs SearXNG when
Podman is there, writes and starts the services, and ends on a healthy
`/v1/health` and one search. It is idempotent.

Then open the dashboard, and in **Settings** choose the mode and the provider.
The next request uses it; the choice is kept across restarts and upgrades.

### 6. Expose it on your network only

Put a reverse proxy with TLS in front of `<vm>:8080` under a name your
LAN or tailnet resolves. **Never route it to the public internet:**
holocron has no authentication, its settings included, so it would be an open
search and fetch proxy that spends your provider credit.

### 7. Check it

```bash
holocron check https://search.example.com
```

Releases carry Linux binaries only; elsewhere, run `check` from a build
of the same tag (`make build`).

### Upgrading

Steps 3 and 5 again with the new release. It brings a newer SearXNG with it: the
image is pinned per release.

### Monitoring and logs

- The dashboard at `https://search.example.com/` shows each provider's
  state, traffic, latency, cost and the last requests; `--dashboard=false`
  turns it off ([SPEC.md § 8.3](SPEC.md#83-the-dashboard-get--and-get-v1stats)).
- Scrape `http://127.0.0.1:8080/v1/metrics` from the VM
  ([SPEC.md § 8.2](SPEC.md#82-metrics-get-v1metrics)), and alert on a
  failed `holocron.service` or on `holocron_cost_usd_total` rising faster
  than you expect.
- holocron logs one line per request to the journal, **including the
  query or the fetched URL**, the client's `User-Agent`, the provider
  that answered and what it cost; `--log-queries=false` leaves queries
  and URLs out of the log and the dashboard
  ([SPEC.md § 10](SPEC.md#10-logging)).

## Building

Go 1.27. `make help` lists the targets.

```sh
make check              # gofmt, go vet, go mod verify, go test
make build              # bin/holocron for this machine
make dist               # dist/: static linux amd64 and arm64 binaries, SHA256SUMS
make release V=X.Y.Z    # check, tag, build, publish and verify a release
```

There is no CI: checks and releases run on a workstation
([SPEC.md § 11](SPEC.md#11-build-dependencies-and-releases)).

## License

[MIT](LICENSE).
