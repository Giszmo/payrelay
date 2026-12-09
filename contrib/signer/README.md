# The pay page's remote signer

`internal/web/signer.js` lets a visitor of the pay page sign with a remote
signer (NIP-46: Amber, a bunker) where the page would otherwise ask a browser
extension. The page loads it only when the visitor asks to connect one.

Nothing in it that touches keys or the protocol is written here: it is
[nostr-tools](https://github.com/nbd-wtf/nostr-tools) (`nip46`, with the
noble and scure libraries it builds on) and
[qrcode-generator](https://github.com/kazuhikoarase/qrcode-generator),
bundled into one file by esbuild. `signer.src.js` is the few lines that tie
them to the page: `bunker(address, onauth, meta)`, `offer({relays, …})` and
`qr(text)`.

## Building it

```sh
contrib/signer/build.sh
```

needs node and npm. It installs the versions pinned in `package.json` and
`package-lock.json` without running any package's install script, and runs

```sh
esbuild signer.src.js --bundle --format=esm --minify --target=es2020 \
  --legal-comments=none --metafile=meta.json --outfile=../../internal/web/signer.js
```

Then it writes `internal/web/signer.LICENSES.txt`, the licence of every
package with code in the bundle, and prints the bundle's size and SHA-256.
Both files are checked in; the relay embeds `signer.js` and serves it at
`/assets/signer.js?v=<start of its SHA-256>`.

To take newer versions: change them in `package.json`, run `npm install
--package-lock-only --ignore-scripts`, read what changed in `nip46`, build,
and run the browser test of the pay page before committing the bundle.

## What the page needs besides

- `-signer-relays` on the relay: the relays named in the `nostrconnect://`
  link the page makes. They must take kind 24133 from anybody and deliver it
  live. Without them only `bunker://` addresses work.
- `-signer-messages` (on by default) puts the relay itself first in that
  link. It carries the conversation for a signer that is signed in to it as
  a member, which Amber does by itself (`internal/gate/signer.go`); for
  everybody else the `-signer-relays` do.
- The pay page's Content-Security-Policy allows connections to any `wss:`
  relay (`renderFor` in `internal/web/site.go`): a signer's address names
  its own relays, and a signer may move the conversation to others. It
  allows `https:` too, for the lookup of a Nostr address (NIP-05) on the
  server it names.
