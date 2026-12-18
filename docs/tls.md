# TLS: one lab CA, trusted explicitly

Everything the lab serves over TLS — the agentgateway edge
(`*.127.0.0.1.nip.io`) and the bundled Dex (`https://dex.127.0.0.1.nip.io:32000/dex`) —
chains to a **lab CA** that `agentlab up` mints per machine into `certs/`
(key 0600, gitignored, never leaves the machine). Every in-cluster consumer
trusts it automatically (muster's trust pool, Backstage, the apiserver's OIDC
flags). Your browser and your Node don't, until you say so:

```bash
agentlab trust      # one sudo prompt; agentlab untrust reverts it
```

`trust` installs `certs/ca.crt` into the system trust store (Linux
`update-ca-certificates`/`update-ca-trust`, the macOS system keychain, the
Windows root store — the same mechanism as mkcert, via smallstep/truststore)
and, when the NSS `certutil` tool is installed, into the Firefox/Chromium NSS
profiles. Every lab URL then gets a green lock, the Dex login included.

On a terminal you rarely type the command: while the CA is untrusted,
`agentlab up` ends by *asking* ("Trust the lab CA now?", one sudo prompt), and
so does `agentlab open portal` before it puts an https lab URL in your browser
— `agentlab trust` is the same code path, for later or for a scripted run
(`agentlab up --trust`) — and either way a browser that was already running
keeps warning until it is restarted once, which the answer says too. Trust changes stay explicit either way: the CA enters
a store only after a yes, off a terminal nothing is asked (`open` prints a
warning and opens anyway, `up` keeps its hint), `down` never touches a trust
store, and `untrust` removes exactly the lab CA.

The CA you are trusting is deliberately narrow:

- **X.509 name constraints** pin it to the lab's own names (`platform.domain`,
  `localhost`, the Dex in-cluster names) and to `127.0.0.0/8`, so a leaked CA
  key cannot sign for the web at large. (Non-critical for old-verifier
  compatibility; Go, OpenSSL, Chrome, Firefox and macOS enforce them anyway.)
- **Leafs live 825 days** — Apple's cap: macOS rejects longer-lived TLS server
  certs *even under a user-trusted root* — and re-mint automatically from the
  unchanged CA, so a leaf rotation never repeats the trust step.
- Changing `platform.domain` **re-mints the CA** (the constraints pin the
  domain). `agentlab up`/`certs` say so loudly: run `agentlab trust` again —
  it also sweeps the replaced CA out of the stores — and recreate a running
  cluster (`agentlab down && agentlab up`), whose apiserver pinned the old CA
  at boot.

Skipping the trust step keeps the old behavior: browser warnings once per
hostname, and `export NODE_EXTRA_CA_CERTS=~/.local/state/agentlab/labs/<lab>/certs/ca.crt` for Node
clients. The headless `*-test` commands trust `certs/ca.crt` directly and
never need any of this.

## Dex on localhost

The issuer stays `https://localhost:<dexPort>/dex`: muster requires a
hostname, and the certificate verifies `localhost`. kind publishes that
port on `127.0.0.1` only. On a host whose system resolver returns `::1` for
`localhost`, a client can therefore try an address with no Dex listener.

agentlab's HTTP and gRPC clients dial the configured localhost Dex port
directly on `127.0.0.1`, preserving the issuer URL, HTTP Host and TLS server
name. This needs no `GODEBUG` resolver override and applies to every proof
using the shared lab transport. Other localhost ports keep their normal
resolution; an externally provisioned `dex.<domain>` issuer uses the lab's
existing domain-to-edge mapping.

## No HSTS, one domain per lab

The lab's edge sends no `Strict-Transport-Security`: Backstage's own header
(180 days, `includeSubDomains`) is dropped on the portal's route. A browser
pins a hostname that sent it, and a pinned hostname whose certificate stops
verifying — a lab recreated with a fresh CA, a CA re-minted for another
domain — is refused with no way past the warning. A second lab on the
machine gets a domain and a loopback address of its own
(`lab2.127.0.0.2.nip.io` on `127.0.0.2:443`, chosen by `configure`;
[Getting started](getting-started.md)), so its hostnames never share a
browser's state with the first lab's. A browser that already pinned
a lab hostname forgets it under `chrome://net-internals/#hsts` (*Delete
domain security policies*) or with its site data.

## Node and Claude Code

With the CA in the system store, Node **>= 22.15** picks it up with one env
var — the per-shell `NODE_EXTRA_CA_CERTS` export is gone:

```bash
export NODE_USE_SYSTEM_CA=1
claude mcp add --transport http muster https://muster.127.0.0.1.nip.io/mcp
```

Older Node keeps needing `NODE_EXTRA_CA_CERTS` (it ignores system stores
entirely); the `agentlab up` output prints the right line for the Node it
detects.

## Known gaps

- **Firefox without `certutil`**: Firefox reads its own NSS database, not the
  system store. `agentlab trust` covers it only when NSS tools are installed
  (`apt install libnss3-tools`, `dnf install nss-tools`, `pacman -S nss`,
  `brew install nss` — then re-run `agentlab trust`). Alternative: set
  `security.enterprise_roots.enabled` to `true` in `about:config`, which
  makes Firefox honor the system store.
- **WSL2**: the browser lives on the Windows side, which has its own trust
  store. `agentlab trust` inside WSL covers curl/Node/Claude Code there;
  import `certs/ca.crt` on the Windows side manually (an admin
  `certutil.exe -addstore root ca.crt`, or certmgr.msc) for the browser.

## Bring your own certificate

If you own a domain you can skip lab-CA trust for the edge entirely: point a
wildcard record (`*.lab.example.com` → 127.0.0.1) at loopback, mint a real
wildcard cert with whatever ACME tooling you already run (certbot, lego,
step, cert-manager — DNS-01, since a laptop lab is not publicly reachable),
and hand the pair to the lab:

```yaml
platform:
  domain: lab.example.com
  tls:
    certFile: /path/to/fullchain.pem
    keyFile: /path/to/privkey.pem
```

The edge then serves your certificate instead of a minted wildcard, and the
Dex issuer under your domain, `https://dex.lab.example.com:32000/dex` (the
`dexPort`), is served with the same pair instead of the lab-CA leaf — so the
pair must cover `dex.<domain>` (a `*.<domain>` wildcard does; `configure` and
`up` refuse a pair that does not). The login hop then shows your certificate
too: no lab-CA trust anywhere in the browser flow. Renewals: re-run `agentlab
platform` after the files change (Dex rolls on the new certificate).

The one issuer URL holds from every vantage point, as it does for every lab
([identity](identity.md#how-the-identity-plumbing-works)):

- **the host** resolves `dex.<domain>` through your wildcard record, to the
  loopback address the edge and the Dex port are published on;
- **the apiserver** in the kind node reads its own hosts file
  (`certs/apiserver-hosts`, mounted over its `/etc/hosts`): `dex.<domain>` on
  loopback, the Dex NodePort — there from its first start, since it reads the
  issuer at boot;
- **every pod**, hostNetwork muster and Backstage included, gets
  `dex.<domain>` from cluster DNS as the `dex-issuer` Service on the same
  port, ahead of the rewrite that sends the rest of the domain to the edge —
  so no `dex-localhost` sidecar is patched.

Every consumer that trusted the lab CA trusts `certs/trust-bundle.crt`
instead: the lab CA plus the certificates of your `certFile`, so a private
or self-signed pair verifies too, and a public one where the system roots are
not consulted (the apiserver's `oidc-ca-file`). The issuer and the
apiserver's `oidc-ca-file` are fixed when the cluster is created: a change of
the domain under it — `platform.tls` on a lab whose cluster still runs the
localhost issuer, or a pair for another domain — is refused by `up` until you
recreate it (`agentlab down`, then `agentlab up`). So is a pair that the
existing apiserver's `oidc-ca-file` does not verify: a cluster created
without `platform.tls` verifies the issuer with the lab CA (`certs/ca.crt`)
alone, so `up` refuses a pair from another CA there before Dex serves it.
