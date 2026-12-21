# Vendored MangaFire key bundle (`signer_bundle.js`)

MangaFire relaunched on **2026-12-17** (build `mf24`, `window.__build`
`a110c4cf1797fcefd8f649b82b71cad1`). The old API (`/api/titles*`) is gone —
every route answers `404 {"message":"The route api/titles could not be found."}`
— and the new one lives under `/api/v2`. It is still a pure SPA: there is no
server-rendered HTML to fall back on, so covers, chapters and the feed all come
from the API.

## The protocol

Every request carries a `vrf` query parameter, appended last:

```
vrf  = keyID "." step "." base64url(HMAC-SHA256(signKey, step "\n" requestURI)[:12])
step = floor(unix seconds / 600), in base 36
```

`requestURI` is the path and query exactly as sent, without the `vrf`. The
server accepts the current step and the one either side, and answers a bad
token with `403` and a JSON `code`:

| code            | meaning                                                         |
|-----------------|-----------------------------------------------------------------|
| `missing_token` | no `vrf`                                                        |
| `invalid_token` | bad MAC (wrong key, or signed over another path or query)       |
| `token_expired` | the step is two or more behind: this machine's clock is off     |
| `key_retired`   | the key ID is not current: **this bundle is stale** (refresh it) |

Every `2xx` answer is `application/octet-stream`: a 12-byte nonce, then
AES-256-GCM (no additional data) over **raw deflate** of the JSON. Errors
(`403`, `404`, `422`) come back as plain JSON. There is no User-Agent check.

Limits measured on the day: the titles listing takes `limit` ≤ 60 and the
chapters listing ≤ 200 (more answers `422`). Fields are snake_case, the title's
hid is `id`, chapter ids are strings (`"7me59zz"`), and the reader URL is
`/title/{hid}-{slug}/chapter/{chapterId}`.

## Where the keys come from

The key ID (`utl` on 2026-12-17, `2z2` since 2026-12-19) and both 32-byte keys (HMAC first, AES second)
are compiled into MangaFire's VM-obfuscated `polyfill-*` chunk. Its namespace
object (`vmO_cf0994` in this build) has `_readKeys()`, which returns
`{ko: keyID, ja: Promise<HMAC key>, es: Promise<AES-GCM key>}` and builds them
with `crypto.subtle.importKey("raw", …)`.

The page also carries a sealed `window.__config`, but it does **not** feed the
keys: the bundle reads the same keys with the real config, a garbage one or
none. So the keys change only when MangaFire ships a new chunk, and then the API
answers `key_retired` until this bundle is refreshed. Nothing the connector
fetches at run time can stand in for that: running the live chunk would need
`esbuild` in the server (goja cannot parse async generators), which was taken
out of the binary on purpose (below).

[`signer.go`](signer.go) runs the lowered bundle in `goja` once per process,
with a shim that records the raw bytes handed to `importKey`; signing and
opening are done in Go. The shim has to fix three goja gaps the bundle swallows
silently (it then reads "no keys"):

- `Uint8Array.from(string)` throws "Value is not an object" in goja and works in
  browsers — patched to split the string first;
- `URLSearchParams`, `FormData`, `Blob`, `XMLHttpRequest`, `fetch` and friends
  must exist (stubs, or declared `undefined`) for the chunk to load;
- the lowering must be strict (`"use strict";` prepended): sloppy mode applies
  Annex-B function hoisting, which shadows the VM's constant pool.

On a breaker trip the Source health panel shows the code: `key_retired` names
this file, `token_expired` names the clock.

## The two files

- `signer_bundle.js` is the upstream chunk, byte for byte (`.gitattributes`
  marks it `-text`: it has bare LFs, and the obfuscator's bytecode lives in
  string literals). `goja` cannot parse it as it comes.
- `signer_bundle.lowered.js` is that chunk lowered by `esbuild` to ES2017 and
  is what the server embeds and runs. It is **generated**: never edit it, and
  never let Git convert its line endings (also `-text`). Before lowering, the
  test replaces the chunk's one import (`import{n as e}from"./rolldown-runtime-….js"`,
  rolldown's `__export` helper, inlined) and strips its `export{…}` — bundling
  instead fails on the import's const binding.

The lowering used to run inside the server, on the first MangaFire request of
every process, which linked `esbuild` into the binary for that one call. It is
done ahead of time now (2026-11): `esbuild` is imported only by the tests,
which made the linux/arm64 server binary 4.7 MB smaller (38.1 MB to 33.4 MB).
`TestLoweredSignerBundleIsCurrent` lowers `signer_bundle.js` again on every test
run and fails if the result is not the embedded file, so the two cannot drift.

## Provenance

- Source: `https://s.mfcdn.nl/build/mf24/assets/polyfill-mxwmvn0mCoA6Udqi.js`
  (369,233 bytes, SHA-256 `BBC83D87…D90F0D31`), imported by the page's `main-*.js`
  (`window.__build` `a41e8de08a6a3e59891ed462bf05aa2a`). Key ID `3kz`.
- Captured: 2026-12-21. Byte for byte upstream; do not hand-edit.
- History — MangaFire rotates the keys about every two days:
  - 2026-12-17, `polyfill-mxrg1ndtBlNeMmVb.js`, build `a110c4cf…`, key `utl`;
    retired 2026-12-19 between 01:55 and 05:00 UTC.
  - 2026-12-19, `polyfill-mxtrzyxoAJ0bjXvX.js`, build `a8296b5b…`, key `2z2`;
    retired 2026-12-21 between 02:03 and 05:17 UTC. A build in between
    (`dc817a63…`, 2026-12-19 evening) kept `2z2`: a new build is not always
    new keys.
  - None of the refreshes needed a code change: the import and export kept
    their shape and only the runtime chunk's file name moved.

## When to refresh

When the connector reports `key_retired` (or `invalid_token`, or answers that
no longer open), MangaFire has shipped new keys. To refresh:

1. Open https://mangafire.to, and find the `polyfill-*.js` chunk in the network
   tab (or in the `main-*.js` imports). Confirm it is the right one: its plain
   text names `_readKeys` and `_signRequest` (the rest hides in the VM).
2. Download it and overwrite `signer_bundle.js` (keep its bytes: no editor
   re-save).
3. Regenerate the lowered copy (from `backend/`):

   ```
   go test ./internal/connectors/native/mangafire/ -run TestLoweredSignerBundleIsCurrent -update-signer
   ```

   If it no longer loads, the chunk's import or export changed shape: adjust
   `signerRuntimeImport` / `signerExports` in `signer_lowered_test.go`.
4. Recapture `TestBundleReadsTheSitesKeys`'s vectors from the same build: a
   sealed answer (base64 of the body of any `2xx` API call made with the new
   keys), the key ID and the signing key's fingerprint. The test then proves the
   bundle reads the keys that open the site's real answers.
5. Check against the live site:

   ```
   go test -tags live -run TestLive -count=1 -v ./internal/connectors/native/mangafire
   ```

   `-count=1` matters — otherwise Go replays a cached PASS.

Cloudflare: MangaFire has put the whole domain behind a managed challenge
before (2026-07, 2026-08). That answers `403` with `Cf-Mitigated: challenge` on
every path, before any token is looked at; the connector reports it as a
"Cloudflare browser challenge" and stands down on its own. It is not a bundle
problem — do not refresh anything for it.
